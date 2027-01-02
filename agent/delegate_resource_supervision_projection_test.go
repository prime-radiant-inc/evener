package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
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
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/children"
	"primeradiant.com/evener/agent/internal/supervision/jobmgr"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// TestWaitForStableSupervisionRunOutlastsDeferredAttentionDrive pins the
// contract of waitForStableSupervisionRun: it must not return while an armed
// delegate attention still owes a run. Arming attention only notifies, and
// driveDelegateAttention refuses the resulting drive whenever the child
// is not drivable yet (mid-run, mid-finalization, or dispose gated) or the
// controller is still busy with the previous generation. The dispose gate
// stands in for those refusals here because it is the one a test can hold open
// deterministically. Without the wait the helper joins the WARM run's already
// closed channel and the caller reads that generation's reported delivery
// instead of the attention generation's private no-action finish.
func TestWaitForStableSupervisionRunOutlastsDeferredAttentionDrive(t *testing.T) {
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

	if !sub.trySetDisposeGate() {
		t.Fatal("could not gate the quiescent stable child")
	}
	armStableSupervisionAttention(t, sub, "attention:deferred", "inspect before the drive is admitted")
	// Release the refused drive only after the helper has had time to observe
	// the idle child, which is the state the stale-channel join returned on.
	go func() {
		time.Sleep(50 * time.Millisecond)
		sub.clearDisposeGate()
		sub.sess.notify()
	}()

	waitForStableSupervisionRun(t, root, fixture.childID)

	finished := latestDelegateControllerRunFinished(t, root.delegateController, fixture.delegateID)
	if finished.Generation != 2 || finished.Disposition != delegatestore.DispositionCompletedNoAction || finished.DeliveryID != "" {
		t.Fatalf("deferred attention finish = %#v, want the attention generation's private no-action", finished)
	}
}

// TestSupervisionRootDrivesAttentionTheChildDropped pins the harness root's
// wake consumer (#3592; the mechanism is on serveSupervisionRootWakes). The
// child drops an attention drive refused on a send's drive guard, and a send
// that gives the guard back does not re-drive the child (releaseDriveGuard).
// The root's retry is the wake this test exercises.
func TestSupervisionRootDrivesAttentionTheChildDropped(t *testing.T) {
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

	if !root.takeSendDriveGuard(sub) {
		t.Fatal("could not take the quiescent stable child's drive guard")
	}
	armStableSupervisionAttention(t, sub, "attention:dropped", "inspect after the dropped drive")
	root.delegateController.retryDelegateAttentionLater()
	releaseDriveGuard(sub)

	waitForStableSupervisionRun(t, root, fixture.childID)

	finished := latestDelegateControllerRunFinished(t, root.delegateController, fixture.delegateID)
	if finished.Generation != 2 || finished.Disposition != delegatestore.DispositionCompletedNoAction || finished.DeliveryID != "" {
		t.Fatalf("dropped attention finish = %#v, want the attention generation's private no-action", finished)
	}
}

// pauseStableTailBeforeRelease starts the stable delegate's next generation
// and parks that generation's finalize tail just before it announces and
// releases the generation, so attention armed meanwhile is refused as busy.
// It returns the tail's completion channel, closed after the tail re-arms
// the remaining attention, and the func that lets the tail go on.
func pauseStableTailBeforeRelease(t *testing.T, root *Session, sub *subagent, fixture coldDelegateFixture) (<-chan struct{}, func()) {
	t.Helper()
	paused, resume := make(chan struct{}), make(chan struct{})
	var resumeOnce sync.Once
	resumeTail := func() { resumeOnce.Do(func() { close(resume) }) }
	t.Cleanup(resumeTail)
	var tailDone chan struct{}
	updateSessionTestConfig(sub.sess, func(cfg *testConfig) {
		cfg.subagentBeforeGenerationAnnounced = func(a *subagent) {
			if tailDone != nil {
				return
			}
			a.mu.Lock()
			tailDone = a.done
			a.mu.Unlock()
			close(paused)
			<-resume
		}
	})
	outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "second generation", 0)
	if outcome.result.Err != nil || outcome.result.Action != "started" {
		t.Fatalf("second generation send = %#v", outcome.result)
	}
	select {
	case <-paused:
	case <-time.After(30 * time.Second):
		t.Fatal("the second generation's finalize tail never reached its announcement")
	}
	return tailDone, resumeTail
}

// TestDelegateResourceSupervision_AttentionRefusedOnAHeldGuardIsRedriven
// pins #3723. Attention armed while the previous generation is still
// finalizing takes the child's drive guard and is refused busy; the finalize
// tail's re-arm drive then lands while that guard is still held and is
// refused on it. The guard holder must drive the child again once it lets
// go. Nothing wakes this root, so only that re-drive can deliver.
func TestDelegateResourceSupervision_AttentionRefusedOnAHeldGuardIsRedriven(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("second result") },
		func(llm.Request) llm.Response {
			return quietYieldResponse("attention-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmDelegateUnservedRoot(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)
	tailDone, resumeTail := pauseStableTailBeforeRelease(t, root, sub, fixture)

	var starts, held atomic.Int32
	updateSessionTestConfig(root, func(cfg *testConfig) {
		cfg.delegateAttentionStartCommitted = func(*subagent) { starts.Add(1) }
		cfg.delegateAttentionBeforeGuardRelease = func(*subagent) {
			if held.Add(1) != 1 {
				return
			}
			// Hold the busy drive's guard while the tail releases the
			// generation and its re-arm drive is refused on that guard.
			resumeTail()
			<-tailDone
		}
	})
	armStableSupervisionAttention(t, sub, "attention:held-guard", "inspect after the held guard")

	// The re-drive runs on the holder's exit, so it has started the
	// attention generation by the time the arm's drive returns.
	if got := starts.Load(); got != 1 {
		t.Fatalf("attention generations started after the guard holder let go = %d, want 1", got)
	}
	waitForStableSupervisionRun(t, root, fixture.childID)
	finished := latestDelegateControllerRunFinished(t, root.delegateController, fixture.delegateID)
	if finished.Generation != 3 || finished.Disposition != delegatestore.DispositionCompletedNoAction || finished.DeliveryID != "" {
		t.Fatalf("re-driven attention finish = %#v, want generation 3's private no-action", finished)
	}
	if got := starts.Load(); got != 1 {
		t.Fatalf("attention generations started = %d, want exactly 1", got)
	}
}

// TestDelegateResourceSupervision_AttentionRedriveThatLosesStops pins that
// the #3723 re-drive cannot loop: a re-drive that is itself refused busy
// re-drives again only if another drive was refused on its own guard. Here
// nothing is, so it stops after one try, and the finalize tail's re-arm
// delivers the attention once, with no second generation.
func TestDelegateResourceSupervision_AttentionRedriveThatLosesStops(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("second result") },
		func(llm.Request) llm.Response {
			return quietYieldResponse("attention-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmDelegateUnservedRoot(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)
	_, resumeTail := pauseStableTailBeforeRelease(t, root, sub, fixture)

	var starts, releases atomic.Int32
	updateSessionTestConfig(root, func(cfg *testConfig) {
		cfg.delegateAttentionStartCommitted = func(*subagent) { starts.Add(1) }
		cfg.delegateAttentionBeforeGuardRelease = func(held *subagent) {
			n := releases.Add(1)
			if n > 2 {
				// A looping re-drive would recurse until the stack overflows.
				t.Fatalf("attention drive %d let the guard go: the re-drive is looping", n)
			}
			if n != 1 {
				return
			}
			// A second drive refused on the busy drive's guard owes the
			// child one re-drive. The tail is still parked, so that
			// re-drive is refused busy too.
			root.driveDelegateAttention(held)
		}
	})
	armStableSupervisionAttention(t, sub, "attention:losing-redrive", "inspect after the losing re-drive")

	if got := releases.Load(); got != 2 {
		t.Fatalf("attention drives that let the guard go without a run = %d, want the busy drive and its one re-drive", got)
	}
	if got := starts.Load(); got != 0 {
		t.Fatalf("attention generations started before the release = %d, want 0", got)
	}
	resumeTail()
	waitForStableSupervisionRun(t, root, fixture.childID)
	finished := latestDelegateControllerRunFinished(t, root.delegateController, fixture.delegateID)
	if finished.Generation != 3 || finished.Disposition != delegatestore.DispositionCompletedNoAction || finished.DeliveryID != "" {
		t.Fatalf("re-armed attention finish = %#v, want generation 3's private no-action", finished)
	}
	if got := starts.Load(); got != 1 {
		t.Fatalf("attention generations started = %d, want exactly 1", got)
	}
}

// TestDelegateResourceSupervision_AttentionRefusedOnANotificationTurnIsRedriven
// pins #3723 for the other drive that holds the guard on an idle child: a
// notification turn. Attention armed while that turn runs is refused on its
// guard, and the turn drives the child again when it ends. Nothing wakes this
// root, so only that re-drive can deliver.
func TestDelegateResourceSupervision_AttentionRefusedOnANotificationTurnIsRedriven(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	inTurn, endTurn := make(chan struct{}), make(chan struct{})
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response {
			close(inTurn)
			<-endTurn
			return quietYieldResponse("drive-ack", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
		func(llm.Request) llm.Response {
			return quietYieldResponse("attention-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmDelegateUnservedRoot(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	var starts atomic.Int32
	updateSessionTestConfig(root, func(cfg *testConfig) {
		cfg.delegateAttentionStartCommitted = func(*subagent) { starts.Add(1) }
	})
	enqueueCompletedJobNotification(t, sub.sess, "job:finished")
	if !root.driveSubagentNotificationTurn(sub) {
		t.Fatal("the child's notification turn did not launch")
	}
	select {
	case <-inTurn:
	case <-time.After(30 * time.Second):
		t.Fatal("the child's notification turn never reached the provider")
	}
	armStableSupervisionAttention(t, sub, "attention:notification-turn", "inspect after the notification turn")
	if got := starts.Load(); got != 0 {
		t.Fatalf("attention generations started during the notification turn = %d, want 0", got)
	}
	close(endTurn)

	// The re-drive starts the generation as the turn ends; without it nothing
	// does.
	testwait.Until(t, "the attention refused on the notification turn's guard to start", func() bool {
		return starts.Load() == 1
	})
	waitForStableSupervisionRun(t, root, fixture.childID)
	finished := latestDelegateControllerRunFinished(t, root.delegateController, fixture.delegateID)
	if finished.Generation != 2 || finished.Disposition != delegatestore.DispositionCompletedNoAction || finished.DeliveryID != "" {
		t.Fatalf("re-driven attention finish = %#v, want generation 2's private no-action", finished)
	}
	if got := starts.Load(); got != 1 {
		t.Fatalf("attention generations started = %d, want exactly 1", got)
	}
}

// warmStableSupervisionDelegate starts the warm run and acknowledges its result.
// It does NOT wait for that run to quiesce: the run's finalizer outlives the
// acknowledged result, because `running` goes false at the top of the finalize
// block and `finalizing` clears only at the end, and a send landing in that
// window is refused as target busy by design. A caller that needs a drivable
// child must wait for quiescence first; the callers that arm attention
// deliberately do not, so that the drive they exercise is the deferred one.
// A deferred drive can end on the root's retry, so the root serves its wakes
// as a served root does (serveSupervisionRootWakes).
func warmStableSupervisionDelegate(t *testing.T, root *Session, fixture coldDelegateFixture) *subagent {
	t.Helper()
	serveSupervisionRootWakes(t, root)
	return warmDelegateUnservedRoot(t, root, fixture)
}

// warmDelegateUnservedRoot is warmStableSupervisionDelegate without the
// root's wake consumer, for a test that must show the child delivers its own
// attention: nothing on the root drives it. Like warmStableSupervisionDelegate,
// a caller that reserves or sends straight after it must wait for quiescence
// first.
func warmDelegateUnservedRoot(t *testing.T, root *Session, fixture coldDelegateFixture) *subagent {
	t.Helper()
	sendAndAcknowledge(t, root, fixture.delegateID, "warm retained runtime")
	sub := root.subagents.get(fixture.childID)
	if sub == nil || sub.sess == nil {
		t.Fatalf("warm stable delegate retained no child session %q", fixture.childID)
	}
	return sub
}

// sendAndAcknowledge sends message to the delegate as its parent and
// acknowledges the result, as the parent's delegate_send does.
func sendAndAcknowledge(t *testing.T, root *Session, delegateID, message string) {
	t.Helper()
	outcome := (delegateRuntime{owner: root}).send(context.Background(), delegateID, message, 60_000)
	if outcome.result.Err != nil || outcome.commit == nil {
		t.Fatalf("send %q = %#v", message, outcome)
	}
	plans, err := outcome.commit.Complete(true)
	if err != nil {
		t.Fatalf("acknowledge %q: %v", message, err)
	}
	if err := root.executeDelegateMutationPlans(plans); err != nil {
		t.Fatalf("execute %q acknowledgement: %v", message, err)
	}
}

func armStableSupervisionAttention(t *testing.T, sub *subagent, attentionID, content string) {
	t.Helper()
	if appended, err := sub.sess.appendDelegateNotificationDurably(attentionID, content); err != nil || !appended {
		t.Fatalf("append stable attention = appended:%t err:%v", appended, err)
	}
	if err := sub.sess.armDelegateAttention(attentionID); err != nil {
		t.Fatalf("arm stable attention: %v", err)
	}
}

type delegateCompletionSnapshot struct {
	requirement  children.Requirement
	outcome      children.Outcome
	terminalSeen bool
	fallback     *delegateFinish
}

func captureStableCompletionSnapshot(ch chan<- delegateCompletionSnapshot) func(*subagent) {
	return func(sub *subagent) {
		controller := sub.sess.delegateController
		controller.mu.Lock()
		live := controller.live[sub.sess.owningDelegateID]
		var lease delegateLease
		if live != nil && live.binding != nil {
			lease = live.binding.Lease()
		}
		controller.mu.Unlock()
		if lease == (delegateLease{}) {
			return
		}
		snapshot, err := controller.completionSnapshot(lease)
		if err != nil {
			return
		}
		select {
		case ch <- snapshot:
		default:
		}
	}
}

func stableSupervisionStopHook(output string) *hooks.Runner {
	runner := hooks.NewRunner(nil, "")
	runner.Add(plugin.HookSubagentStop, plugin.RegisteredHook{
		Matcher: "*",
		Type:    "command",
		Command: "printf '%s' " + shellquote.Literal(output),
		Timeout: 5,
	})
	return runner
}

func assertSingleRecoveryNudge(t *testing.T, adapter *fakeAdapter) {
	t.Helper()
	requests := adapter.Requests()
	if len(requests) == 0 {
		t.Fatal("provider received no requests")
	}
	last := requests[len(requests)-1]
	// The reminder text depends on whether the delegate already sent a
	// non-terminal update; either way exactly one reminder must land.
	got := countMessageText(last.Messages, wrapHookContext(communicateNudge("communicate"))) +
		countMessageText(last.Messages, wrapHookContext(communicateUpdateNudge("communicate")))
	if got != 1 {
		t.Fatalf("recovery nudge count in final request = %d, want exactly one: %#v", got, last.Messages)
	}
}

func supervisionRequestCount(adapter *fakeAdapter) int {
	adapter.mu.Lock()
	defer adapter.mu.Unlock()
	return len(adapter.requests)
}

func containsDelegateSalvageWarning(warnings []string) bool {
	for _, warning := range warnings {
		if strings.Contains(warning, "partial draft salvaged") && strings.Contains(warning, "delegate_send") {
			return true
		}
	}
	return false
}

func packetWarnings(packet *delegatestore.TerminalPacket) []string {
	if packet == nil {
		return nil
	}
	return packet.Warnings
}

func newStableQuietSupervisionHarness(t *testing.T) (*Session, *delegateTreeController, delegateLease, *agenttest.FakeClock) {
	t.Helper()
	clock := agenttest.NewFakeClockAt(time.Date(2026, 8, 14, 9, 0, 0, 0, time.UTC))
	root := newDelegateAttentionTestSession(t)
	root.clock = clock
	controller, _ := newDelegateControllerTestHarness(t, 1, 1)
	controller.rootRuntime = root
	root.delegateController = controller
	seedDelegateControllerRunning(t, controller, "dlg_target", "")
	child := &Session{clock: clock, delegateController: controller}
	controller.live["dlg_target"].bindFixtureRuntime(child)
	controller.live["dlg_target"].activityAt = clock.Now()
	return root, controller, delegateLease{delegateID: "dlg_target", generation: 1}, clock
}

func pendingQuietAttention(t *testing.T, root *Session) []string {
	t.Helper()
	fold, err := attentionfold.Read(transcriptPath(root.stateDir, root.id), root.id)
	if err != nil {
		t.Fatalf("read quiet attention: %v", err)
	}
	return append([]string(nil), fold.Order...)
}

// The child's initial-prompt session namer runs detached and can outlive the
// run, taking the session lock to name and save the session. Quiescence
// waits for it, so a test reading the child's meta, name or lock-guarded
// state right after the wait doesn't race it (#4009).
func TestStableSupervisionQuiescenceWaitsForTheChildNamer(t *testing.T) {
	t.Parallel()
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
	})
	released, releaseNamer := context.WithCancel(context.Background())
	fixture.client.Register(&agenttest.ScriptedAdapter{Provider: testSessionNamerProvider, Responder: func(request llm.Request) llm.Response {
		<-released.Done()
		return llm.Response{Provider: testSessionNamerProvider, Model: request.Model, Message: llm.Assistant(`{"name":"Slow Name"}`)}
	}})
	root := restoreSupervisionRoot(t, fixture, nil)
	// Registered after the root's Close cleanup so it runs first: a failure
	// before the namer is released must not leave it blocked for Close to
	// wait out.
	t.Cleanup(releaseNamer)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	// With every earlier stage quiet, the blocked namer alone must still hold
	// the child; only then is it released.
	const namerPending = "1 session namer runs pending"
	testwait.Until(t, "the blocked namer to be the only refusal left", func() bool {
		return stableSupervisionRefusal(sub) == namerPending
	})
	releaseNamer()
	waitForStableSupervisionRun(t, root, fixture.childID)
	sub.sess.mu.Lock()
	title := sub.sess.naming.Status()
	sub.sess.mu.Unlock()
	if title.Pending != 0 || title.Name != "Slow Name" {
		t.Fatalf("quiescence returned with %d child namer runs pending and name %q, want none pending and the slow namer's name", title.Pending, title.Name)
	}
}

// TestDelegateResourceSupervision_WatchFilteredFoldDoesNotDuplicateHistory pins
// that filtering the fold's input must not move the publication merge boundary.
//
// Withholding a pending watch row from the fold's input shortens the slice the
// summarizer sees. That shortened length is NOT the publication merge boundary:
// publishFoldedHistory carries concurrent turns by appending
// s.history[snapLen:] onto the folded result, so shrinking snapLen to the
// filtered length makes every turn between the two look like a turn that
// arrived during the fold, and the fold re-appends history it already folded.
// The gate would then duplicate ordinary conversation in exchange for
// withholding one notice.
//
// The shape that shows it: a deferred row in the MIDDLE of history, with turns
// after it, so the removal is not simply a truncation of the tail.
//
// Honest note on the red proof: with preManageLen shortened to the filtered
// length this test DOES fail, but it fails earlier, at the request's own
// budget admission -- the re-appended turns inflate the estimate before the
// duplicate-turn assertion is reached. The assertion below is the precise
// statement of the defect; the red proof is the prepare error above it.
func TestDelegateResourceSupervision_WatchFilteredFoldDoesNotDuplicateHistory(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)
	// Small on purpose: the duplication this pins must be caught by the
	// duplicate-turn assertion below, not by the request later exceeding the
	// token budget, which would be a different failure wearing this test's name.
	seedSessionHistory(t, sub.sess, 4)

	deferred := delivery.JobNotification{
		Kind:   delivery.JobNotificationKindWatch,
		JobID:  "job:fold-duplicate",
		Status: delivery.JobNotificationEventWatch,
		Reason: "watch send failed",
	}
	attentionID := deferredWatchAttentionID(deferred)
	notice := sub.sess.formatJobNotificationReminder([]deliverableJobNotification{{Notification: deferred}})
	if _, err := sub.sess.appendDelegateNotificationDurably(attentionID, notice); err != nil {
		t.Fatalf("append the deferred watch notice: %v", err)
	}
	// Ordinary turns AFTER the deferred row, so the filter's removal is interior.
	sub.sess.mu.Lock()
	for i := range 2 {
		turn := schema.NewTurn(schema.TurnSteering, llm.User(fmt.Sprintf("after the deferred watch %d", i)))
		sub.sess.history = append(sub.sess.history, turn)
	}
	before := len(sub.sess.history)
	sub.sess.mu.Unlock()

	forcePressureAbove(t, sub.sess, sub.sess.contextMgr.CheckpointThreshold)
	sub.sess.elicitNoteFn = func(context.Context, []schema.Turn) (string, error) { return "note", nil }
	if _, err := sub.sess.prepareModelRequestWithError(context.Background(), 0, new(events.RoundTimings)); err != nil {
		t.Fatalf("unleased model request on the stable child = %v, want it to carry its ordinary work", err)
	}
	sub.sess.mu.Lock()
	defer sub.sess.mu.Unlock()
	// A fold summarizes, so the history may SHRINK. It must never GROW by
	// re-appending turns that were in the snapshot it folded.
	if len(sub.sess.history) > before {
		t.Fatalf("history after the filtered fold = %d turns, want <= %d: the fold re-appended turns it already folded", len(sub.sess.history), before)
	}
	// The sharpest statement of the same fact: the deferred row is what was
	// withheld, and the turns after it are still each present exactly once.
	after := make(map[string]int, len(sub.sess.history))
	for _, turn := range sub.sess.history {
		if turn.StableTurnID != "" {
			after[turn.StableTurnID]++
		}
	}
	for id, count := range after {
		if count > 1 {
			t.Fatalf("durable fold published turn %q %d times, want it exactly once", id, count)
		}
	}
}

// TestDelegateResourceSupervision_UnleasedWatchFilterReadsTheFoldUnderTheAttentionLock
// pins the lock the unleased watch filter's fold read must hold.
//
// The fold reader resumes from a cursor the session keeps resident
// (attentionfold.Cursor), and every writer that moves that cursor — a
// watch delivery, a resolution, a parent wake read — holds attentionMu. A read
// taken outside that lock is an unsynchronized pair with all of them.
//
// The rule is stated deterministically through the fold-read seam: a read that
// finds attentionMu takeable is a read running without it. The seam wraps every
// read this path makes, so no ordering trick is needed to prove the hold. The
// projection carries one pending watch row, because a projection with no watch
// row is answered by the prescan and reads no fold at all.
func TestDelegateResourceSupervision_UnleasedWatchFilterReadsTheFoldUnderTheAttentionLock(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	const watchRowID = "watch:lock-proof-row:1"
	if appended, err := sub.sess.appendDelegateNotificationDurably(watchRowID, "row "+watchRowID); err != nil || !appended {
		t.Fatalf("append attention row %q = appended:%t err:%v", watchRowID, appended, err)
	}

	var reads, unlocked atomic.Int64
	updateSessionTestConfig(sub.sess, func(cfg *testConfig) {
		cfg.delegateAttentionReadFold = func(path, sessionID string) (attentionfold.Fold, error) {
			reads.Add(1)
			if sub.sess.attentionMu.TryLock() {
				sub.sess.attentionMu.Unlock()
				unlocked.Add(1)
			}
			return attentionfold.Read(path, sessionID)
		}
	})
	defer updateSessionTestConfig(sub.sess, func(cfg *testConfig) { cfg.delegateAttentionReadFold = nil })
	kept, droppedAt := sub.sess.dropUnleasedWatchAttentionTurns(context.Background(), []schema.Turn{
		{Kind: schema.TurnSteering, AttentionID: watchRowID, Message: llm.User("row " + watchRowID)},
		{Kind: schema.TurnUserInput, Message: llm.User("ordinary resident turn")},
	})
	if reads.Load() == 0 {
		t.Fatal("the pending-watch filter never reached the fold: this proof needs the read it guards")
	}
	if unlocked.Load() != 0 {
		t.Fatalf("%d fold read(s) ran with attentionMu takeable, want every read under the lock", unlocked.Load())
	}
	if !slices.Equal(droppedAt, []int{0}) || len(kept) != 1 {
		t.Fatalf("filtered projection = kept %d turn(s), dropped %v, want the pending watch row withheld and the ordinary turn kept", len(kept), droppedAt)
	}
}

// TestDelegateResourceSupervision_UnleasedProjectionWithholdsBothWatchRowProducers
// pins that the unleased projection recognizes a watch row by EITHER identity
// its producers write: the send rail's watch: row and the deferral's
// watchdefer: row. A filter that knows only one of them is blind to a live
// notice arriving through the other.
//
// Identity, not position or content, is the test: the rows are constructed with
// the two identities and an ordinary turn, and the settled delegate row beside
// them is the control a coarse "drop every attention turn" filter fails.
func TestDelegateResourceSupervision_UnleasedProjectionWithholdsBothWatchRowProducers(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)
	if !sub.sess.stableChildTurnNeedsLease(context.Background()) {
		t.Fatal("the child is not the unleased stable-turn case this test needs")
	}

	const (
		sendRowID    = "watch:send-rail-row:1"
		deferRowID   = "watchdefer:deferred-row:1"
		settledRowID = "delegate:settled-row"
		ordinaryText = "ordinary resident turn"
	)
	for _, id := range []string{sendRowID, deferRowID, settledRowID} {
		if appended, err := sub.sess.appendDelegateNotificationDurably(id, "row "+id); err != nil || !appended {
			t.Fatalf("append attention row %q = appended:%t err:%v", id, appended, err)
		}
	}
	if err := sub.sess.resolveAttentionDurably([]string{settledRowID}, attentionfold.Consumed); err != nil {
		t.Fatalf("resolve the settled control row: %v", err)
	}
	fold, err := attentionfold.Read(transcriptPath(sub.sess.stateDir, sub.sess.id), sub.sess.id)
	if err != nil {
		t.Fatalf("read the child's attention fold: %v", err)
	}
	pending := fold.PendingIDs()
	if !slices.Contains(pending, sendRowID) || !slices.Contains(pending, deferRowID) {
		t.Fatalf("pending attention rows = %v, want both watch producers' rows pending", pending)
	}
	if slices.Contains(pending, settledRowID) {
		t.Fatalf("pending attention rows = %v, want the control row settled", pending)
	}

	kept, droppedAt := sub.sess.dropUnleasedWatchAttentionTurns(context.Background(), []schema.Turn{
		{Kind: schema.TurnSteering, AttentionID: sendRowID, Message: llm.User("row " + sendRowID)},
		{Kind: schema.TurnSteering, AttentionID: deferRowID, Message: llm.User("row " + deferRowID)},
		{Kind: schema.TurnSteering, AttentionID: settledRowID, Message: llm.User("row " + settledRowID)},
		{Kind: schema.TurnUserInput, Message: llm.User(ordinaryText)},
	})
	if !slices.Equal(droppedAt, []int{0, 1}) {
		t.Fatalf("dropped positions = %v, want both watch rows and nothing else", droppedAt)
	}
	if len(kept) != 2 || kept[0].AttentionID != settledRowID || kept[1].Message.Text() != ordinaryText {
		t.Fatalf("kept turns = %#v, want the settled row and the ordinary turn", kept)
	}
}

// A child delegate settles attention in delegatestore, not in its transcript: a
// watch frame presented and resolved by a leased generation leaves no
// TurnAttentionResolution behind. The unleased projection must keep that settled
// frame while still withholding a frame whose journal row is pending.
func TestUnleasedWatchFilterKeepsJournalResolvedFrame(t *testing.T) {
	t.Parallel()
	sess, _ := newCompactableSession(t)
	controller, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, controller, "dlg_watch", "")
	sess.delegateController = controller
	sess.owningDelegateID = "dlg_watch"
	const (
		resolvedID   = "watch:journal-resolved:1"
		unresolvedID = "watch:journal-pending:1"
	)
	for _, row := range []struct{ id, text string }{
		{resolvedID, "resolved watch frame"},
		{unresolvedID, "pending watch frame"},
	} {
		if _, err := sess.appendDelegateNotificationDurably(row.id, row.text); err != nil {
			t.Fatalf("append watch row %q: %v", row.id, err)
		}
	}
	if err := controller.forgetDelegateAttention("dlg_watch", resolvedID); err != nil {
		t.Fatalf("resolve the settled watch row: %v", err)
	}
	fold, err := attentionfold.Read(transcriptPath(sess.stateDir, sess.id), sess.id)
	if err != nil {
		t.Fatalf("read the child's attention fold: %v", err)
	}
	if _, legacy := fold.Resolutions[resolvedID]; legacy {
		t.Fatal("test setup: the settled watch row has a transcript resolution marker")
	}
	kept, droppedAt := sess.dropUnleasedWatchAttentionTurns(context.Background(), []schema.Turn{
		{Kind: schema.TurnSteering, AttentionID: resolvedID, Message: llm.User("resolved watch frame")},
		{Kind: schema.TurnSteering, AttentionID: unresolvedID, Message: llm.User("pending watch frame")},
	})
	if !slices.Equal(droppedAt, []int{1}) {
		t.Fatalf("dropped positions = %v, want only the journal-pending watch row", droppedAt)
	}
	if len(kept) != 1 || kept[0].AttentionID != resolvedID {
		t.Fatalf("kept turns = %#v, want the journal-resolved watch frame kept", kept)
	}
}

// TestDelegateResourceSupervision_SkillRebuildWithholdsAPendingWatchRow pins the
// skill-rebuild path: a pending watch row that lands after a request's snapshot
// must not ride into the rebuilt request through the appended tail or through
// the planning copy of the resident history.
//
// The rebuild is provoked the way the delivery path provokes it: a pending skill
// obligation whose recorded identity cannot be resolved appends a typed
// notification turn, and the same dispatch rebuilds so the notification reaches
// the model. The control row appended beside the watch row proves the rebuild
// really carried the appended tail; if the rebuild never ran, the control is
// absent too and this test fails on its own vacuity check rather than passing.
func TestDelegateResourceSupervision_SkillRebuildWithholdsAPendingWatchRow(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	// An obligation with no recorded identity cannot be re-prepared, so the
	// delivery path records a typed notification and sets appendedNotifications.
	sub.sess.mu.Lock()
	sub.sess.skills.Lifecycle().Obligations = append(sub.sess.skills.Lifecycle().Obligations, schema.SkillDeliveryObligation{
		InvocationID: "inv-rebuild-withhold",
		Route:        "model_tool",
	})
	sub.sess.skills.Lifecycle().Revision++
	sub.sess.mu.Unlock()

	// Both rows land after this request's snapshot and are appended as-is by the
	// rebuild. The delegate row is the control: it is pending durable attention
	// too, and only a watch row may be withheld.
	const (
		controlMarker = "control row carried by the rebuild"
		watchMarker   = "watch row the rebuild must not carry"
	)
	var landOnce sync.Once
	updateSessionTestConfig(sub.sess, func(cfg *testConfig) {
		cfg.afterModelHistorySnapshot = func() {
			landOnce.Do(func() {
				if _, err := sub.sess.appendDelegateNotificationDurably("delegate:rebuild-control", controlMarker); err != nil {
					t.Errorf("append the rebuild control row: %v", err)
				}
				if _, err := sub.sess.appendDelegateNotificationDurably("watch:rebuild-row:1", watchMarker); err != nil {
					t.Errorf("append the watch row: %v", err)
				}
			})
		}
	})

	prepared, err := sub.sess.prepareModelRequestWithError(context.Background(), 0, new(events.RoundTimings))
	history := prepared.history
	if err != nil {
		t.Fatalf("unleased model request on the stable child = %v", err)
	}
	carried := make(map[string]bool, len(history))
	for _, msg := range history {
		text := msg.Text()
		carried[controlMarker] = carried[controlMarker] || strings.Contains(text, controlMarker)
		carried[watchMarker] = carried[watchMarker] || strings.Contains(text, watchMarker)
	}
	if !carried[controlMarker] {
		t.Fatal("the rebuilt request does not carry the appended control row: the rebuild never ran, so this proof is vacuous")
	}
	if carried[watchMarker] {
		t.Fatal("the rebuilt request carries the pending watch row: the appended tail bypassed the unleased projection")
	}
	// And the row is still owed: withholding is not resolution.
	fold, err := attentionfold.Read(transcriptPath(sub.sess.stateDir, sub.sess.id), sub.sess.id)
	if err != nil {
		t.Fatalf("read the child's attention fold: %v", err)
	}
	if !slices.Contains(fold.PendingIDs(), "watch:rebuild-row:1") {
		t.Fatalf("pending attention rows = %v, want the withheld watch row still pending", fold.PendingIDs())
	}
}

// TestDelegateResourceSupervision_AfterActionSeesTheUnleasedProjection pins that
// a tool round's AfterAction snapshot obeys the same withholding rule as the
// request that follows it: a still-pending watch row must not reach the context
// strategy either.
//
// The settled row is the control: it is attention the child already presented,
// so it is conversation and stays in the snapshot.
func TestDelegateResourceSupervision_AfterActionSeesTheUnleasedProjection(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)
	if !sub.sess.stableChildTurnNeedsLease(context.Background()) {
		t.Fatal("the child is not the unleased stable-turn case this test needs")
	}

	const (
		watchID       = "watch:after-action-row:1"
		settledID     = "delegate:after-action-settled"
		watchMarker   = "watch row handed to the strategy"
		settledMarker = "settled row handed to the strategy"
	)
	for id, marker := range map[string]string{watchID: watchMarker, settledID: settledMarker} {
		if appended, err := sub.sess.appendDelegateNotificationDurably(id, marker); err != nil || !appended {
			t.Fatalf("append attention row %q = appended:%t err:%v", id, appended, err)
		}
	}
	if err := sub.sess.resolveAttentionDurably([]string{settledID}, attentionfold.Consumed); err != nil {
		t.Fatalf("resolve the settled control row: %v", err)
	}

	probe := &afterActionCapture{spyStrategy: &spyStrategy{}}
	probe.onAfterAction = func(history []schema.Turn) {
		var sawWatch, sawSettled bool
		for _, turn := range history {
			switch {
			case strings.Contains(turn.Message.Text(), watchMarker):
				sawWatch = true
			case strings.Contains(turn.Message.Text(), settledMarker):
				sawSettled = true
			}
		}
		if sawWatch {
			t.Error("the strategy's AfterAction history holds a pending watch row: the snapshot bypassed the unleased projection")
		}
		if !sawSettled {
			t.Error("the strategy's AfterAction history lost the settled control row: the filter dropped conversation, not withheld work")
		}
	}
	sub.sess.strategy = probe
	if err := sub.sess.notifyStrategyAfterAction(context.Background()); err != nil {
		t.Fatalf("notifyStrategyAfterAction: %v", err)
	}
	if probe.AfterActionCount() != 1 {
		t.Fatalf("strategy AfterAction calls = %d, want 1: the snapshot assertion never ran", probe.AfterActionCount())
	}
}

// TestDelegateResourceSupervision_FilteredFoldKeepsTheInFlightBoundary pins the
// in-flight boundary across a round > 0 fold whose input dropped a pending watch
// row.
//
// The boundary indexes the projection this round expands, and that projection is
// the filtered one: the withheld row is not in the fold's input, so the fold's
// own shrink cannot account for it. Both halves of the correction are exercised,
// one per ordering:
//
//   - The watch row sits before the boundary, so the boundary must step down for
//     the withheld row and then take the fold's shrink.
//   - The watch row sits at or after the boundary, so only the length the shrink
//     is measured from can move it.
//
// Ground truth is the marked in-flight turn's actual post-fold position, not a
// re-derived index: the marked turn is the first in-flight turn and the fold
// preserves it, so a boundary that miscounts leaves it pointing at a different
// turn.
func TestDelegateResourceSupervision_FilteredFoldKeepsTheInFlightBoundary(t *testing.T) {
	for _, tc := range []struct {
		name string
		// watchBeforeBoundary places the withheld row inside the in-flight
		// region; otherwise the boundary opens before the row arrives.
		watchBeforeBoundary bool
	}{
		{name: "watch row before the boundary", watchBeforeBoundary: true},
		{name: "watch row after the boundary", watchBeforeBoundary: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newColdDelegateFixture(t, "")
			fixture.adapter.setSteps([]func(llm.Request) llm.Response{
				func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
			})
			root := restoreSupervisionRoot(t, fixture, nil)
			// The injected watch row queues delegate attention; leave the root
			// unserved so its retry cannot drive a concurrent generation over
			// this setup.
			sub := warmDelegateUnservedRoot(t, root, fixture)
			waitForStableSupervisionRun(t, root, fixture.childID)
			if !sub.sess.stableChildTurnNeedsLease(context.Background()) {
				t.Fatal("the child is not the unleased stable-turn case this test needs")
			}
			// No elicited note on this fold: it would inject an extra turn whose
			// own correction is a different test's subject.
			sub.sess.elicitNoteFn = func(context.Context, []schema.Turn) (string, error) { return "", nil }

			seedNumberedSessionHistory(t, sub.sess, 12) // more than PreserveRecentTurns: forces a real fold
			const watchID = "watch:boundary-row:1"
			const markedText = "in-flight turn keep me"
			if !tc.watchBeforeBoundary {
				sub.sess.mu.Lock()
				sub.sess.turnBoundaries.InFlight = len(sub.sess.history)
				sub.sess.mu.Unlock()
			}
			if _, err := sub.sess.appendDelegateNotificationDurably(watchID, "withheld watch row"); err != nil {
				t.Fatalf("append the pending watch row: %v", err)
			}
			if tc.watchBeforeBoundary {
				sub.sess.mu.Lock()
				sub.sess.turnBoundaries.InFlight = len(sub.sess.history)
				sub.sess.mu.Unlock()
			}
			// The marked turn is the first in-flight turn; two more keep it far
			// enough from the tail that the fold preserves it.
			sub.sess.mu.Lock()
			sub.sess.history = append(sub.sess.history,
				schema.NewTurn(schema.TurnUserInput, llm.User(markedText)),
				schema.NewTurn(schema.TurnUserInput, llm.User("turn after the marked one 0")),
				schema.NewTurn(schema.TurnUserInput, llm.User("turn after the marked one 1")),
			)
			preHistory := append([]schema.Turn{}, sub.sess.history...)
			sub.sess.mu.Unlock()
			if indexOfTurnText(preHistory, markedText) < 0 {
				t.Fatalf("test setup invalid: %q is not in the %d-turn history", markedText, len(preHistory))
			}

			// The compaction manager's exact measurement is keyed to the turn count
			// it was recorded at, and the projection this fold receives is one turn
			// shorter than the resident history (the withheld row). Recording it at
			// the resident length would make the manager fall back to a character
			// estimate and never reach the fold, so it is recorded at the length the
			// fold will actually see.
			cw := sub.sess.contextMgr.EstimateUsage(nil, 0).Window
			if cw <= 0 {
				t.Fatalf("context window size is %d; cannot force pressure", cw)
			}
			sub.sess.contextMgr.RecordInputTokens(int(0.93*float64(cw))+1, len(preHistory)-1, "")

			if _, err := sub.sess.prepareModelRequestWithError(context.Background(), 1, new(events.RoundTimings)); err != nil {
				t.Fatalf("round 1 model request on the stable child = %v", err)
			}

			postHistory := currentHistory(t, sub.sess)
			if len(postHistory) >= len(preHistory) {
				t.Fatalf("test setup didn't force an actual fold: history len %d -> %d", len(preHistory), len(postHistory))
			}
			want := indexOfTurnText(postHistory, markedText)
			if want < 0 {
				t.Fatalf("the in-flight turn did not survive the fold: test setup invalid (post-fold history of %d turns)", len(postHistory))
			}
			sub.sess.mu.Lock()
			got := sub.sess.turnBoundaries.InFlight
			sub.sess.mu.Unlock()
			if got != want {
				t.Fatalf("replay.Boundaries.InFlight = %d after a %d-turn fold (history %d -> %d), want %d: the boundary does not account for the withheld watch row",
					got, len(preHistory)-len(postHistory), len(preHistory), len(postHistory), want)
			}
		})
	}
}

// TestDelegateResourceSupervision_FailedWatchDeferralStaysOwedForTheLeasedRun
// pins the retry half of the deferral split (LIFE-01, #2340). A watch notice
// whose durable append FAILS is not durable, so the unleased turn must not
// carry it: the writer would put it into this reminder and settle it before
// admission could see the failure, and the notice would be gone. It goes back
// on the queue instead, owed and untouched, while the ordinary completion in
// the same batch rides the turn.
func TestDelegateResourceSupervision_FailedWatchDeferralStaysOwedForTheLeasedRun(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	// Only the durable ATTENTION append fails: every fold read the append
	// verifies against is refused, which is the append refusing. The ordinary
	// reminder write that carries the completion does not read this fold, so
	// the turn still runs and the mixed batch keeps its ordinary half.
	injected := errors.New("injected attention append failure")
	setFoldFault := func(fault func(string, string) (attentionfold.Fold, error)) {
		sub.sess.mu.Lock()
		sub.sess.cfg.testOnly.delegateAttentionReadFold = fault
		sub.sess.mu.Unlock()
	}
	setFoldFault(func(string, string) (attentionfold.Fold, error) { return attentionfold.Fold{}, injected })
	t.Cleanup(func() { setFoldFault(nil) })

	seedOwnedDurablePending(t, sub.sess.jobManager, "job_failed_deferral", jobstore.JobShell)
	sub.sess.enqueueJobNotification(delivery.JobNotification{
		JobID:   "job_failed_deferral",
		JobType: "shell",
		Status:  "completed",
	})
	sub.sess.enqueueJobNotification(jobmgr.WatchSendDiagnosticNotification("watch:failed-deferral", "job:failed-deferral", "watch send failed: delivery_id=failed"))
	if queuedWatchNotices(t, sub.sess) != 1 || queuedOrdinaryNotices(t, sub.sess) != 1 {
		t.Fatal("the mixed batch did not land as one watch notice plus one ordinary completion")
	}

	markProcessing(sub.sess)
	if !sub.sess.acceptNotificationInput(context.Background(), "unleased-failed-deferral") {
		t.Fatal("the mixed batch was refused whole: the ordinary completion can never be delivered on any retry")
	}

	// The notice could not be made durable, so it stays OWED on the queue: a
	// writer that settled it here would have lost it.
	if queuedWatchNotices(t, sub.sess) != 1 {
		t.Fatal("a watch notice whose durable append failed left the queue: an unleased turn settled a notice nothing made durable")
	}
	// The ordinary completion beside it was carried by the turn: it waits for
	// the request that will present its reminder.
	carried := sub.sess.jobNotificationsAwaitingRequest()
	var carriedCompletion bool
	for _, d := range carried {
		if d.Notification.JobID == "job_failed_deferral" {
			carriedCompletion = true
		}
	}
	if !carriedCompletion {
		t.Fatalf("notifications awaiting the request = %#v, want the ordinary completion", carried)
	}

	// While the append is still refused, a second split keeps the notice owed
	// rather than dropping it.
	applyUnleasedWatchSplit(t, sub.sess)
	if queuedWatchNotices(t, sub.sess) != 1 {
		t.Fatal("a failed deferral consumed the notice: nothing would ever present it")
	}

	// With the append working again the split makes the notice durable attention
	// and the queue lets go of it.
	setFoldFault(nil)
	if kept := applyUnleasedWatchSplit(t, sub.sess); len(kept) != 0 {
		t.Fatalf("notices carried by the recovered split = %v, want the watch notice deferred and nothing else", carriedNotificationJobIDs(kept))
	}
	if got := queuedWatchNotices(t, sub.sess); got != 0 {
		t.Fatalf("watch notices still queued = %d, want 0 after the append succeeded", got)
	}
	fold, err := attentionfold.Read(transcriptPath(sub.sess.stateDir, sub.sess.id), sub.sess.id)
	if err != nil {
		t.Fatalf("read the child's attention fold: %v", err)
	}
	if !slices.ContainsFunc(fold.Order, func(id string) bool {
		return strings.HasPrefix(id, deferredWatchAttentionPrefix)
	}) {
		t.Fatalf("child attention rows = %v, want the recovered watch notice under %q", fold.Order, deferredWatchAttentionPrefix)
	}
}

// TestDelegateResourceSupervision_ForcedFoldWithholdsAPendingWatchRow pins the
// pending-watch projection filter on the FORCED fold path, which every
// compact_context, model-recovery and /compact fold shares.
//
// A forced fold is a summarizer call on an unleased turn, so it obeys the same
// rule as a request: a pending watch row must not ride into the summary,
// because the summary is what later requests expand. Without the filter the row
// is folded into the summary and the leased generation that was owed it never
// presents it.
//
// The observable is the fold's own layer event: the checkpoint layer reports
// the history it was handed. The row sits mid-history with ordinary turns on
// both sides, so its omission shortens the input the fold sees by exactly one
// turn.
//
// Two invariants ride beside it. Publication must still merge from the
// UNFILTERED snapshot length: the turns after the withheld row are already in
// the snapshot the fold took, so a boundary lowered to the filtered length
// would re-append them as concurrent arrivals and duplicate ordinary history.
// And the row itself must survive the fold: it is pending durable attention, so
// the leased generation it waits for is still owed it.
func TestDelegateResourceSupervision_ForcedFoldWithholdsAPendingWatchRow(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)
	if !sub.sess.stableChildTurnNeedsLease(context.Background()) {
		t.Fatal("the child is not the unleased stable-turn case this test needs")
	}

	// The row is a real deferral: the split below writes it under the identity
	// the filter reads back, so this test cannot pass on a row the production
	// deferral path would never have produced.
	deferred := jobmgr.WatchSendDiagnosticNotification("watch:forced-fold-withhold", "job:forced-fold-withhold", "watch send failed: delivery_id=forced-fold")
	// Hold the wake the deferral arms. Its leased generation presents the row,
	// so running it here would settle the very row this fold must withhold.
	sub.sess.mu.Lock()
	previousNotify := sub.sess.notifyFunc
	sub.sess.mu.Unlock()
	sub.sess.SetNotifyFunc(func() {})
	t.Cleanup(func() { sub.sess.SetNotifyFunc(previousNotify) })
	sub.sess.enqueueJobNotification(deferred)
	attentionID := deferredWatchAttentionID(deferred)
	if kept := applyUnleasedWatchSplit(t, sub.sess); len(kept) != 0 {
		t.Fatalf("notices carried by the split = %v, want the watch notice deferred and nothing else", carriedNotificationJobIDs(kept))
	}
	deferredFold, err := attentionfold.Read(transcriptPath(sub.sess.stateDir, sub.sess.id), sub.sess.id)
	if err != nil {
		t.Fatalf("read the child's attention fold: %v", err)
	}
	if !slices.Contains(deferredFold.PendingIDs(), attentionID) {
		t.Fatalf("pending attention rows = %v, want %q", deferredFold.PendingIDs(), attentionID)
	}

	// Ordinary turns on both sides make the withhold an interior removal, not a
	// truncation of the tail.
	const (
		lead = 10
		tail = 10
	)
	sub.sess.mu.Lock()
	var seeded []schema.Turn
	for i := range lead {
		seeded = append(seeded, schema.NewTurn(schema.TurnUserInput, llm.User(fmt.Sprintf("lead %d", i))))
	}
	for i := range tail {
		seeded = append(seeded, schema.NewTurn(schema.TurnUserInput, llm.User(fmt.Sprintf("tail %d", i))))
	}
	sub.sess.history = append(append([]schema.Turn{}, seeded[:lead]...), sub.sess.history...)
	sub.sess.history = append(sub.sess.history, seeded[lead:]...)
	before := len(sub.sess.history)
	rowAt := -1
	for i, turn := range sub.sess.history {
		if turn.AttentionID == attentionID {
			rowAt = i
		}
	}
	sub.sess.mu.Unlock()
	if rowAt <= 0 || rowAt >= before-1 {
		t.Fatalf("the pending watch row sits at %d of %d turns, want it interior to ordinary history", rowAt, before)
	}

	// The layer events are the fold's own report of what it was handed.
	var (
		layersMu sync.Mutex
		layers   []events.ContextCompactionData
	)
	// checkpointSeen closes the first time the reader consumes a checkpoint
	// layer event. The fold emits it synchronously, before foldWithForceCompact
	// returns, but only the reader has seen it: stopping the reader first would
	// drop the very event this proof reads.
	stopReading := make(chan struct{})
	readerDone := make(chan struct{})
	checkpointSeen := make(chan struct{})
	var stopOnce sync.Once
	t.Cleanup(func() { stopOnce.Do(func() { close(stopReading) }) })
	go func() {
		defer close(readerDone)
		var sawCheckpoint sync.Once
		for {
			select {
			case ev := <-sub.sess.Events():
				if data, ok := ev.Data.(events.ContextCompactionData); ok {
					layersMu.Lock()
					layers = append(layers, data)
					layersMu.Unlock()
					if data.Layer == "checkpoint" {
						sawCheckpoint.Do(func() { close(checkpointSeen) })
					}
				}
			case <-stopReading:
				return
			}
		}
	}()

	if ok, refusal := sub.sess.foldWithForceCompact(context.Background(), "", nil, triggerAuto, false); !ok {
		t.Fatalf("forced fold = %v %v, want it published", ok, refusal)
	}
	testwait.Until(t, "the forced fold's checkpoint layer event to reach its reader", func() bool {
		select {
		case <-checkpointSeen:
			return true
		default:
			return false
		}
	})
	stopOnce.Do(func() { close(stopReading) })
	<-readerDone
	layersMu.Lock()
	published := append([]events.ContextCompactionData(nil), layers...)
	layersMu.Unlock()
	foldedIn := -1
	for _, layer := range published {
		if layer.Layer == "checkpoint" {
			foldedIn = layer.TurnsBefore
			break
		}
	}
	// The withheld row is the only turn the fold may not see, so the fold's
	// input is the snapshot minus exactly that row. Equality with the unfiltered
	// snapshot is the red state: the row rode into the summary.
	if foldedIn < 0 {
		t.Fatal("the fold published no checkpoint layer event, so this proof never saw its input")
	}
	if foldedIn >= before {
		t.Fatalf("the fold was handed %d turns of a %d-turn snapshot, want the pending watch row withheld", foldedIn, before)
	}
	if want := before - 1; foldedIn != want {
		t.Fatalf("the fold was handed %d turns, want %d: only the pending watch row may be withheld", foldedIn, want)
	}

	sub.sess.mu.Lock()
	defer sub.sess.mu.Unlock()
	// Publication merged from the UNFILTERED snapshot length: no turn of the
	// snapshot came back a second time.
	seen := make(map[string]int, len(sub.sess.history))
	for _, turn := range sub.sess.history {
		if turn.StableTurnID != "" {
			seen[turn.StableTurnID]++
		}
	}
	for id, count := range seen {
		if count > 1 {
			t.Fatalf("the forced fold published turn %q %d times, want it exactly once: the merge boundary must stay the unfiltered snapshot length", id, count)
		}
	}
	if len(sub.sess.history) > before {
		t.Fatalf("history after the fold = %d turns, want <= %d: the fold re-appended turns it already folded", len(sub.sess.history), before)
	}
	// The row is still owed: pending durable attention survives the fold, so the
	// leased generation it waits for still presents it.
	rowKept := slices.ContainsFunc(sub.sess.history, func(turn schema.Turn) bool {
		return turn.AttentionID == attentionID
	})
	if !rowKept {
		t.Fatalf("the pending watch row is gone from history after the fold, want it preserved for its leased generation")
	}
}

// TestDelegateResourceSupervision_RestartCancellationNoticeKeysOnTheBatch pins
// the identity of the coalesced restart-cancellation notice.
//
// The notice is coalesced once per receiver, and its row is consumed by the
// generation that presents it. An identity that names only the receiver then
// deduplicates a LATER restart's cancellations against that consumed row: no
// new row, no arm, and the delegate never learns that the watches it registered
// since then are gone. Keying on the cancelled generations tells the two
// batches apart while a retry of the same batch still deduplicates.
func TestDelegateResourceSupervision_RestartCancellationNoticeKeysOnTheBatch(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmDelegateUnservedRoot(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	jm := sub.sess.jobManager
	if jm == nil || !jm.TestHasWatchAttention() {
		t.Fatal("the stable child's job manager has no watch-attention route wired")
	}
	sub.sess.mu.Lock()
	previousNotify := sub.sess.notifyFunc
	sub.sess.mu.Unlock()
	var wakes atomic.Int64
	sub.sess.SetNotifyFunc(func() { wakes.Add(1) })
	t.Cleanup(func() { sub.sess.SetNotifyFunc(previousNotify) })

	first := []*jobstore.WatchRecord{{
		WatchID:           "watch_first_batch",
		Generation:        "1",
		Target:            "job_gone",
		ReceiverSessionID: sub.sess.id,
	}}
	jm.TestSetWatchesLostAtRestore(first)
	if err := jm.NotifyRestartCancelledCallbackWatches(); err != nil {
		t.Fatalf("notify the first restart cancellation: %v", err)
	}
	firstID := jobmgr.RestartCancelledCallbackWatchAttentionID(sub.sess.id, first)
	if wakes.Load() == 0 {
		t.Fatal("the first cancellation armed no wake")
	}

	// The generation that presents the row consumes it, which is the state a
	// retry and a later batch both have to answer for.
	if err := root.delegateController.forgetDelegateAttention(sub.sess.owningDelegateID, firstID); err != nil {
		t.Fatalf("consume the first cancellation row: %v", err)
	}
	wakesAfterConsume := wakes.Load()

	// A retry of the SAME batch deduplicates: the row is already there and
	// consumed, so nothing new is appended and no wake is published.
	jm.TestSetWatchesLostAtRestore(first)
	if err := jm.NotifyRestartCancelledCallbackWatches(); err != nil {
		t.Fatalf("retry the first restart cancellation: %v", err)
	}
	if got := wakes.Load(); got != wakesAfterConsume {
		t.Fatalf("wakes after retrying the same batch = %d, want %d: a duplicate notice was published", got, wakesAfterConsume)
	}

	// A LATER restart cancelling a new generation is a new notice: its own row
	// and its own wake.
	second := []*jobstore.WatchRecord{{
		WatchID:           "watch_second_batch",
		Generation:        "2",
		Target:            "job_gone",
		ReceiverSessionID: sub.sess.id,
	}}
	jm.TestSetWatchesLostAtRestore(second)
	if err := jm.NotifyRestartCancelledCallbackWatches(); err != nil {
		t.Fatalf("notify the second restart cancellation: %v", err)
	}
	secondID := jobmgr.RestartCancelledCallbackWatchAttentionID(sub.sess.id, second)
	if secondID == firstID {
		t.Fatalf("both batches derived attention identity %q: a later batch would deduplicate against the consumed row", secondID)
	}
	if got := wakes.Load(); got <= wakesAfterConsume {
		t.Fatalf("wakes after the second batch = %d, want more than %d: the new cancellation armed nothing", got, wakesAfterConsume)
	}
	fold, err := attentionfold.Read(transcriptPath(sub.sess.stateDir, sub.sess.id), sub.sess.id)
	if err != nil {
		t.Fatalf("read the child's attention fold: %v", err)
	}
	if _, exists := fold.Content[secondID]; !exists {
		t.Fatalf("child attention rows = %v, want the second batch's cancellation under %q", fold.Order, secondID)
	}
	if !slices.Contains(fold.PendingIDs(), secondID) {
		t.Fatalf("pending attention rows = %v, want the second batch's cancellation pending under %q", fold.PendingIDs(), secondID)
	}
}

// queuedJobNotifications snapshots the session's own notification queue without
// draining it, so a test can assert what a turn would actually be offered
// rather than what it did with a batch it already took.
func queuedJobNotifications(t *testing.T, sess *Session) []delivery.JobNotification {
	t.Helper()
	sess.pendingJobNotifsMu.Lock()
	defer sess.pendingJobNotifsMu.Unlock()
	return pendingJobNotifications(&sess.jobNotifs)
}

// queuedWatchNotices counts the watch-typed notices still queued on the
// session's own rail.
func queuedWatchNotices(t *testing.T, sess *Session) int {
	t.Helper()
	var queued int
	for _, n := range queuedJobNotifications(t, sess) {
		if n.IsWatch() {
			queued++
		}
	}
	return queued
}

// queuedOrdinaryNotices counts the non-watch notices still queued on the
// session's own rail.
func queuedOrdinaryNotices(t *testing.T, sess *Session) int {
	t.Helper()
	return len(queuedJobNotifications(t, sess)) - queuedWatchNotices(t, sess)
}

// applyUnleasedWatchSplit runs THE RULE's split over the session's current
// queue exactly as a notification turn does at its opening write, and returns
// the notices the turn would carry. It mirrors acceptNotificationInput's
// filter → awaiting-request → split sequence, so a test drives the same code
// the turn drives.
func applyUnleasedWatchSplit(t *testing.T, sess *Session) []deliverableJobNotification {
	t.Helper()
	jobNotifs, retryJobNotifs, injectedJobNotifs := sess.filterDeliverableJobNotifications(sess.drainJobNotifications())
	jobNotifs, injectedJobNotifs = sess.withoutAwaitingRequest(jobNotifs), sess.withoutAwaitingRequest(injectedJobNotifs)
	sess.requeueJobNotifications(retryJobNotifs)
	sess.requeueJobNotifications(sess.markJobNotificationsDelivered(injectedJobNotifs))
	return sess.deferUnleasedWatchNotices(context.Background(), jobNotifs)
}

// carriedNotificationJobIDs reports which notices in kept the turn would write
// into its reminder.
func carriedNotificationJobIDs(kept []deliverableJobNotification) []string {
	out := make([]string, 0, len(kept))
	for _, d := range kept {
		out = append(out, d.Notification.JobID)
	}
	return out
}

// TestDelegateResourceSupervision_RestartCancelledCallbackWatchBecomesLeasedAttention
// pins the route a restart-CANCELLED callback watch takes to a stable delegate
// receiver. The notice names a watch, and only a leased generation presents a
// watch notice, so an unleased turn must not carry it: the receiver's steering
// queue would present it beside a claim that no watch is behind it and leave no
// durable row for the generation that may present it.
//
// The row under the receiver's identity is the durable half, and the
// controller's committed wake for that identity is the leased half: an arm that
// published a wake is what a generation may drive from.
func TestDelegateResourceSupervision_RestartCancelledCallbackWatchBecomesLeasedAttention(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmDelegateUnservedRoot(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	jm := sub.sess.jobManager
	if jm == nil || !jm.TestHasWatchAttention() {
		t.Fatal("the stable child's job manager has no watch-attention route wired")
	}
	// Hold the wake instead of letting it drive: the arm publishes the wake and
	// then wakes the receiver, and a driving receiver presents the row and
	// resolves it before the assertions below can read the armed state.
	sub.sess.mu.Lock()
	previousNotify := sub.sess.notifyFunc
	sub.sess.mu.Unlock()
	var wakes atomic.Int64
	sub.sess.SetNotifyFunc(func() { wakes.Add(1) })
	t.Cleanup(func() { sub.sess.SetNotifyFunc(previousNotify) })
	// The shape restore leaves: a no-send callback watch whose receiver is the
	// child itself. A send watch is a different rail and is skipped here.
	lost := []*jobstore.WatchRecord{{
		WatchID:           "watch_cancelled",
		Generation:        "1",
		Target:            "job_gone",
		ReceiverSessionID: sub.sess.id,
	}}
	jm.TestSetWatchesLostAtRestore(lost)
	if err := jm.NotifyRestartCancelledCallbackWatches(); err != nil {
		t.Fatalf("notify restart-cancelled callback watches: %v", err)
	}
	if wakes.Load() == 0 {
		t.Fatal("the cancellation armed no wake: a leased generation would never be driven for the row")
	}

	attentionID := jobmgr.RestartCancelledCallbackWatchAttentionID(sub.sess.id, lost)
	fold, err := attentionfold.Read(transcriptPath(sub.sess.stateDir, sub.sess.id), sub.sess.id)
	if err != nil {
		t.Fatalf("read the child's attention fold: %v", err)
	}
	_, ok := fold.Content[attentionID]
	if !ok {
		t.Fatalf("child attention rows = %v, want the cancellation under %q", fold.Order, attentionID)
	}
	if !isWatchNoticeAttentionID(attentionID) {
		t.Fatalf("attention identity %q does not read as a watch notice: an unleased projection would present it", attentionID)
	}
	// The leased half: the controller holds a published wake for the row, which
	// is what a generation drives from.
	controller := sub.sess.delegateController
	_, committed := controller.attentionCommittedWakeIDsForTest(fixture.delegateID)[attentionID]
	if !committed {
		t.Fatalf("controller committed no wake for %q: the row would wait for a drive that never comes", attentionID)
	}
	// And it did not ride the steering queue, which is the presentation a leased
	// generation alone may make.
	if got := sub.sess.peekNotifications(); got != 0 {
		t.Fatalf("queued notifications after the cancellation = %d, want 0: the notice is durable attention, not steering", got)
	}
	if sub.sess.hasPendingSteering() {
		t.Fatal("the cancellation landed in the child's steering queue, where an unleased turn would present it")
	}
}

// TestDelegateResourceSupervision_StableAncestorReceiverTakesRestartCancellationAsLeasedAttention
// pins the receiver set a restart's callback-watch cancellation resolves
// against. A callback watch on a DESCENDANT's shell job lives in the
// descendant's job manager and names the ANCESTOR as its receiver, so the
// notice reaches the descendant's route while the receiver sits above it. A
// walk down the descendant's own subtree cannot find that receiver, and the
// fallback it leaves is steering — which an unleased turn presents, beside a
// claim no watch is behind, and with no durable row for the generation that may
// present it.
func TestDelegateResourceSupervision_StableAncestorReceiverTakesRestartCancellationAsLeasedAttention(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_parent", "")
	seedDelegateControllerIdle(t, c, "dlg_child", "dlg_parent")
	const (
		parentSessionID = "child-dlg_parent"
		childSessionID  = "child-dlg_child"
	)
	parent := newBareStableRuntimeSession(t, c, "dlg_parent", parentSessionID)
	child := newBareStableRuntimeSession(t, c, "dlg_child", childSessionID)
	// A receiver that is no live stable delegate keeps the steering fallback the
	// caller installs; this is the control that proves the positive case below
	// is routing on the receiver's kind rather than on any session id at all.
	if child.routeStableWatchAttention("sess_plain_subagent", "watch:plain:1", jobmgr.CallbackWatchesCancelledAtRestartMessage) {
		t.Fatal("a receiver that is not a stable delegate was routed to durable attention, want the steering fallback")
	}

	attentionID := jobmgr.RestartCancelledCallbackWatchAttentionID(parentSessionID, []*jobstore.WatchRecord{{
		WatchID:           "watch_descendant_shell",
		Generation:        "1",
		Target:            "job_descendant_shell",
		ReceiverSessionID: parentSessionID,
	}})
	if !child.routeStableWatchAttention(parentSessionID, attentionID, jobmgr.CallbackWatchesCancelledAtRestartMessage) {
		t.Fatal("a stable ancestor receiver was not resolved from the descendant's watch sources: the notice falls back to steering an unleased turn presents")
	}

	fold, err := attentionfold.Read(transcriptPath(c.stateDir, parentSessionID), parentSessionID)
	if err != nil {
		t.Fatalf("read the receiver's attention fold: %v", err)
	}
	if !slices.Contains(fold.PendingIDs(), attentionID) {
		t.Fatalf("receiver attention rows = %v, want the cancellation pending under %q", fold.PendingIDs(), attentionID)
	}
	if !isWatchNoticeAttentionID(attentionID) {
		t.Fatalf("attention identity %q does not read as a watch notice: an unleased projection would present it", attentionID)
	}
	// The leased half: the receiver's controller holds a published wake for the
	// row, which is what a generation drives from.
	_, committed := c.attentionCommittedWakeIDsForTest("dlg_parent")[attentionID]
	if !committed {
		t.Fatalf("controller committed no wake for %q: the row would wait for a drive that never comes", attentionID)
	}
	for _, receiver := range []*Session{parent, child} {
		if receiver.hasPendingSteering() {
			t.Fatalf("session %q holds the cancellation in its steering queue, where an unleased turn would present it", receiver.id)
		}
		if got := receiver.peekNotifications(); got != 0 {
			t.Fatalf("session %q queued %d notifications, want the cancellation carried as durable attention alone", receiver.id, got)
		}
	}
}

// newBareStableRuntimeSession is a live stable delegate runtime carrying only
// what this file's routes and the attention fold read: its identity, its
// controller, its owning delegate and a transcript in the controller's state
// directory. It is registered in the controller's live set, which is the set
// the watch-source lookup answers from.
func newBareStableRuntimeSession(t *testing.T, c *delegateTreeController, delegateID, sessionID string) *Session {
	t.Helper()
	writer, err := transcript.NewWriter(transcriptPath(c.stateDir, sessionID), transcript.Header{SessionID: sessionID})
	if err != nil {
		t.Fatalf("create runtime transcript %q: %v", sessionID, err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	runtime := &Session{
		id:                    sessionID,
		stateDir:              c.stateDir,
		delegateController:    c,
		delegateRootSessionID: c.rootSessionID,
		owningDelegateID:      delegateID,
		state:                 SessionIdle,
	}
	runtime.attachTranscript(writer, nil)
	c.mu.Lock()
	c.live[delegateID] = &delegateLiveState{runtime: runtime}
	c.mu.Unlock()
	return runtime
}

// TestDelegateResourceSupervision_UnleasedProjectionSkipsTheFoldWithoutWatchRows
// pins the cost side of the unleased watch filter: a projection holding no
// watch row at all is answered from the turns in hand, with no attention fold
// read. The fold read is the expensive half (it resumes from a resident cursor
// under attentionMu), and an unleased turn's ordinary history pays it on every
// request otherwise.
//
// The second phase is the guard against a vacuous proof: the SAME session and
// seam must read the fold once a watch row is present, so a zero count above
// can only be the prescan's answer.
func TestDelegateResourceSupervision_UnleasedProjectionSkipsTheFoldWithoutWatchRows(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)
	if !sub.sess.stableChildTurnNeedsLease(context.Background()) {
		t.Fatal("the child is not the unleased stable-turn case this test needs")
	}

	var reads atomic.Int64
	updateSessionTestConfig(sub.sess, func(cfg *testConfig) {
		cfg.delegateAttentionReadFold = func(path, sessionID string) (attentionfold.Fold, error) {
			reads.Add(1)
			return attentionfold.Read(path, sessionID)
		}
	})
	defer updateSessionTestConfig(sub.sess, func(cfg *testConfig) { cfg.delegateAttentionReadFold = nil })

	// An unleased snapshot with ordinary history and a settled delegate row, and
	// no watch row of either producer.
	kept, droppedAt := sub.sess.dropUnleasedWatchAttentionTurns(context.Background(), []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("ordinary resident turn")},
		{Kind: schema.TurnSteering, AttentionID: "delegate:settled-report", Message: llm.User("delegate report")},
	})
	if reads.Load() != 0 {
		t.Fatalf("fold reads for a projection with no watch row = %d, want 0: the filter opened the fold it did not need", reads.Load())
	}
	if len(droppedAt) != 0 || len(kept) != 2 {
		t.Fatalf("filtered projection = kept %d turn(s), dropped %v, want the snapshot untouched", len(kept), droppedAt)
	}

	// The same projection with a pending watch row does read the fold, and holds
	// that row back.
	const watchRowID = "watch:prescan-proof-row:1"
	if appended, err := sub.sess.appendDelegateNotificationDurably(watchRowID, "row "+watchRowID); err != nil || !appended {
		t.Fatalf("append attention row %q = appended:%t err:%v", watchRowID, appended, err)
	}
	kept, droppedAt = sub.sess.dropUnleasedWatchAttentionTurns(context.Background(), []schema.Turn{
		{Kind: schema.TurnSteering, AttentionID: watchRowID, Message: llm.User("row " + watchRowID)},
		{Kind: schema.TurnSteering, AttentionID: "delegate:settled-report", Message: llm.User("delegate report")},
	})
	if reads.Load() == 0 {
		t.Fatal("the filter never read the fold for a projection holding a pending watch row: the zero count above proves nothing")
	}
	if !slices.Equal(droppedAt, []int{0}) || len(kept) != 1 || kept[0].AttentionID != "delegate:settled-report" {
		t.Fatalf("filtered projection = kept %#v, dropped %v, want the pending watch row withheld and the settled row kept", kept, droppedAt)
	}
}

// TestDelegateResourceSupervision_IdleStableDelegateTimerRoutesThroughLeasedAttention
// pins the end-to-end timer path on an idle stable delegate with no other
// pending work: a real repeat_seconds timer fires through the parent's real
// wake callback, unleased acceptance defers it to durable attention, and the
// parent re-drives the child under a lease to present the timer note in one
// provider request and settle the row. Mixed-batch ordinary completions are
// covered separately by
// TestDelegateResourceSupervision_MixedBatchCarriesTheCompletionAndDefersTheWatch.
func TestDelegateResourceSupervision_IdleStableDelegateTimerRoutesThroughLeasedAttention(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("leased timer handled") },
	})
	clockAt := time.Date(2026, 3, 4, 9, 0, 0, 0, time.UTC)
	clk := agenttest.NewFakeClockAt(clockAt)
	root := restoreSupervisionRoot(t, fixture, clk)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)
	if !sub.sess.stableChildTurnNeedsLease(context.Background()) {
		t.Fatal("the child is not the unleased stable-turn case this test needs")
	}

	// The timer is installed through the production create path on the child's
	// own manager, so its fire is the cadence's own work.
	jm := sub.sess.jobManager
	const timerNote = "timer-note-sentinel"
	if _, err := jm.ConfigureWatch(watch.Request{Operation: "create", Source: "self", Target: watch.Caller, RepeatSeconds: 60, Note: timerNote}); err != nil {
		t.Fatalf("create the child's timer watch: %v", err)
	}

	// Fire the timer through the real parent wake callback with no shell
	// completion queued. The idle child's unleased acceptance must defer the
	// tick to durable attention, and the parent must re-drive it under a lease
	// to present the timer note in a single provider request and settle the row.
	preFireRequests := supervisionRequestCount(fixture.adapter)
	clk.Advance(60 * time.Second)
	testwait.Until(t, "the leased generation to present the timer notice", func() bool {
		if supervisionRequestCount(fixture.adapter) <= preFireRequests {
			return false
		}
		return requestsContain(fixture.adapter.Requests()[preFireRequests:], timerNote)
	})
	waitForStableSupervisionRun(t, root, fixture.childID)
	if got := supervisionRequestCount(fixture.adapter) - preFireRequests; got != 1 {
		t.Fatalf("provider requests for timer-only wake = %d, want 1", got)
	}
	// The store row is the authority: a presented deferred-watch row is
	// consumed out of the child's queue, with no transcript resolution marker.
	pendingTimer, err := sub.sess.pendingDelegateAttentionIDs()
	if err != nil {
		t.Fatalf("read child attention: %v", err)
	}
	settledTimerRow := slices.ContainsFunc(pendingTimer, func(id string) bool {
		return strings.HasPrefix(id, deferredWatchAttentionPrefix)
	})
	if settledTimerRow {
		t.Fatalf("pending child attention = %v, want no %q row", pendingTimer, deferredWatchAttentionPrefix)
	}
}

// TestProgressTicksCarryDistinctDeliveryOrdinals pins the identity half of the
// progress cadence (LIFE-01, #2340). A progress_interval_ms watch is not a
// timer, but every tick is still its own delivery: without an ordinal, two
// ticks of one watch derive one durable attention identity -- same watch, same
// job, same reason -- and the second is dropped as a replay of the first.
func TestProgressTicksCarryDistinctDeliveryOrdinals(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	start := time.Unix(1_700_000_000, 0).UTC()
	var notified []delivery.JobNotification
	nowAt := start
	jm.SetTestHooks(jobmgr.TestHooks{
		Clock: agenttest.NewFakeClockAt(start),
		Now:   func() time.Time { return nowAt },
		WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
			return func(n delivery.JobNotification) { notified = append(notified, n) }
		},
	})
	run, err := jm.NewDelayedShell(jobmgr.ShellSpec{Command: "x"})
	if err != nil {
		t.Fatalf("NewDelayedShell: %v", err)
	}
	if err := jm.CommitDelayedShell(run); err != nil {
		t.Fatalf("CommitDelayedShell: %v", err)
	}
	rec := run.Rec
	res, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, ProgressIntervalMS: watch.MinProgressIntervalMS})
	if err != nil {
		t.Fatalf("ConfigureWatch: %v", err)
	}
	nowAt = start.Add(time.Duration(watch.MinProgressIntervalMS) * time.Millisecond)
	if keep, ok := jm.TestFireProgressTick(res.WatchID); !ok || !keep {
		t.Fatal("the first progress tick retired the watch")
	}
	if _, err := run.Output.Append([]byte("second delivery\n")); err != nil {
		t.Fatal(err)
	}
	nowAt = start.Add(2 * time.Duration(watch.MinProgressIntervalMS) * time.Millisecond)
	if keep, ok := jm.TestFireProgressTick(res.WatchID); !ok || !keep {
		t.Fatal("the tick after new output retired the watch")
	}
	if len(notified) != 2 {
		t.Fatalf("delivered ticks = %d, want 2", len(notified))
	}
	first, second := notified[0], notified[1]
	if first.DeliveryOrdinal != 1 || second.DeliveryOrdinal != 2 {
		t.Fatalf("tick ordinals = %d, %d, want 1, 2", first.DeliveryOrdinal, second.DeliveryOrdinal)
	}
	if first.OriginWatchID == "" || first.OriginWatchID != second.OriginWatchID {
		t.Fatalf("tick origin watch ids = %q, %q, want one non-empty watch id", first.OriginWatchID, second.OriginWatchID)
	}
	if deferredWatchAttentionID(first) == deferredWatchAttentionID(second) {
		t.Fatalf("both ticks derive attention identity %q: the second would be dropped as a replay", deferredWatchAttentionID(first))
	}
}

// TestLongRunningRemindersCarryDistinctDeliveryIDs pins the identity rule on
// the long-running shell reminder (LIFE-01, #2340). Every fire says the same
// thing about the same jobs, so each fire carries its own delivery ID and two
// fires derive two durable attention identities.
func TestLongRunningRemindersCarryDistinctDeliveryIDs(t *testing.T) {
	t.Parallel()
	r := newReminderRig(t)
	r.startShell(t)

	r.advance(delivery.LongRunningJobSilenceInterval)
	first := r.reminders()
	if len(first) != 1 {
		t.Fatalf("first reminder count = %d, want 1", len(first))
	}
	r.advance(delivery.LongRunningJobSilenceInterval)
	second := r.reminders()
	if len(second) != 1 {
		t.Fatalf("second reminder count = %d, want 1", len(second))
	}
	if deferredWatchAttentionID(first[0]) == deferredWatchAttentionID(second[0]) {
		t.Fatalf("both reminders derive attention identity %q: the second would be dropped as a replay", deferredWatchAttentionID(first[0]))
	}
}

// TestLongRunningReminderAfterRestoreAppendsBesideThePreRestoreRow pins that
// identity across a restore. A fresh job manager on the same transcript and
// delegate restarts every in-process counter it owns, while the pre-restore
// reminder's durable attention row survives in the transcript. An identity
// derived from such a counter would hand the new reminder the old row's
// identity, and the append would reject it as conflicting content instead of
// presenting the new reminder.
//
// The retry half is pinned with it: the same notice appended twice keeps one
// row, so a retry of a reminder that already landed deduplicates.
func TestLongRunningReminderAfterRestoreAppendsBesideThePreRestoreRow(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	// Two managers over ONE job store, each with its own running shell job and
	// each firing the real reminder cadence: that is the restore shape, where
	// the second manager's in-process counters start from zero while the first
	// manager's durable attention row is still in the transcript. The managers
	// live under their own session id so they cannot disturb the child's own
	// job manager; only the attention target is the child.
	reminderManager := identifier.MustNewSessionID()
	const command = "go test ./..."
	fireReminder := func(t *testing.T) delivery.JobNotification {
		t.Helper()
		var fired []delivery.JobNotification
		jm, err := jobmgr.NewNoSync(sub.sess.stateDir, reminderManager, func(n delivery.JobNotification) {
			fired = append(fired, n)
		})
		if err != nil {
			t.Fatalf("open reminder job manager: %v", err)
		}
		clock := agenttest.NewFakeClock()
		jm.SetReminderClock(clock)
		startAt := clock.Now().Add(-2 * delivery.LongRunningJobSilenceInterval)
		freezeClockAt(jm, startAt)
		run, err := jm.NewDelayedShell(jobmgr.ShellSpec{Command: command})
		if err != nil {
			t.Fatalf("create the long-running shell job: %v", err)
		}
		if err := jm.CommitDelayedShell(run); err != nil {
			t.Fatalf("commit the long-running shell job: %v", err)
		}
		freezeClockAt(jm, clock.Now())
		jm.ArmLongRunningReminder()
		clock.Advance(delivery.LongRunningJobSilenceInterval)
		clock.Drain()
		// Crash rather than close: the runtime goes away, the store keeps what
		// it appended, which is what a restart leaves behind.
		crashJobManager(t, jm)
		var reminders []delivery.JobNotification
		for _, n := range fired {
			if n.IsLongRunningJobsReminder() {
				reminders = append(reminders, n)
			}
		}
		if len(reminders) != 1 {
			t.Fatalf("reminders fired = %d, want 1", len(reminders))
		}
		return reminders[0]
	}

	before := fireReminder(t)
	if _, err := sub.sess.persistDeferredWatchNotice(before); err != nil {
		t.Fatalf("persist the pre-restore reminder: %v", err)
	}
	beforeID := deferredWatchAttentionID(before)

	after := fireReminder(t)
	afterID := deferredWatchAttentionID(after)
	if afterID == beforeID {
		t.Fatalf("the post-restore reminder reused attention identity %q: the append would reject it as conflicting content", beforeID)
	}
	if _, err := sub.sess.persistDeferredWatchNotice(after); err != nil {
		t.Fatalf("append the post-restore reminder beside the pre-restore row: %v", err)
	}
	fold, err := attentionfold.Read(transcriptPath(sub.sess.stateDir, sub.sess.id), sub.sess.id)
	if err != nil {
		t.Fatalf("read the child's attention fold: %v", err)
	}
	for _, wantID := range []string{beforeID, afterID} {
		if _, ok := fold.Content[wantID]; !ok {
			t.Fatalf("child attention rows = %v, want %q", fold.Order, wantID)
		}
	}

	// Retrying the SAME notice re-derives the same identity and content, so the
	// append is a no-op: the fold keeps exactly one row for it. A retry that
	// re-derived a fresh identity would add a second row for the same notice.
	if _, err := sub.sess.persistDeferredWatchNotice(after); err != nil {
		t.Fatalf("retry the same reminder: %v", err)
	}
	retried, err := attentionfold.Read(transcriptPath(sub.sess.stateDir, sub.sess.id), sub.sess.id)
	if err != nil {
		t.Fatalf("read the child's attention fold after the retry: %v", err)
	}
	rows := 0
	for _, id := range retried.Order {
		if id == afterID {
			rows++
		}
	}
	if rows != 1 {
		t.Fatalf("rows for the retried reminder = %d, want 1: the retry must deduplicate against its own row", rows)
	}
}

// TestDelegateResourceSupervision_LiveWatchedCommandNoticeReachesTheFinalizingDrain pins the notice
// a finalizing stable delegate must still receive: an output_match match on a
// background command the delegate itself owns, fired while that command is
// still running.
//
// The delegate has ended its own turn and is parked in its owned-job drain
// waiting for that command. The parent's loop-boundary sweep reads the child's
// queue and tries to drive it; the child is finalizing, so the drive is
// refused. Refusing the DRIVE must not consume the NOTICE: the drain the child
// is already parked in runs under the run's lease, and that turn is the reader
// that presents the notice. A sweep that moved the notice off the queue on its
// way past would hand it to the one reader that cannot present it -- no new
// generation can start while this one is finalizing -- and the run would wait
// for a readiness line the model never sees.
//
// The fire and the sweep are placed inside the child's own park, so no drain
// pass can run between them and the ordering under test is exact.
//
// The assertion is the provider request the drain makes: it carries the watch's
// own note while the watched command is still alive. That is the notice arriving
// at the leased generation, not merely still being queued somewhere.
func TestDelegateResourceSupervision_LiveWatchedCommandNoticeReachesTheFinalizingDrain(t *testing.T) {
	t.Parallel()

	const note = "watch delivery under test"
	var fired sync.Once
	var fixture *ownedJobDrainFixture
	parked := func(s *Session, ready, cancelled <-chan struct{}) {
		if s == nil || s.owningDelegateID == "" {
			return
		}
		// The drain parks as soon as the child is finalizing, which is before
		// the fixture exists and before the watch below is installed. Firing
		// then would spend the only fire on a watch that does not exist yet.
		select {
		case <-ready:
		case <-cancelled:
			return
		}
		fired.Do(func() {
			// The command the delegate owns is still alive and prints the
			// readiness line now, which is the fire.
			line := []byte("server ready\n")
			s.jobManager.FeedJobOutputWithProvenance(fixture.shellJobID, line, int64(len(line)), nil)
			// The parent's sweep, with the notice queued and the child
			// finalizing.
			fixture.parent.driveChildrenWithUndeliveredAttention()
		})
	}
	fixture = newOwnedJobDrainFixtureWithParkedHook(t, parked)

	// A watch on the delegate's OWN live background command, waiting for the
	// readiness line the command prints from inside the park below.
	if _, err := fixture.child.sess.jobManager.ConfigureWatch(watch.Request{
		Operation:   "create",
		Target:      fixture.shellJobID,
		OutputMatch: "server ready",
		Note:        note,
	}); err != nil {
		t.Fatalf("configure the output_match watch: %v", err)
	}
	// The fixture and the watch are both in place, so the parked hook may fire.
	fixture.releaseParked()

	// The drain's next turn reaches the model with the notice: no other
	// notification in this fixture carries the note, and the leased drain is the
	// only turn that can present it.
	testwait.UntilSeen(t, "the drain's provider request carrying the watch notice", func() (bool, string) {
		requests := fixture.adapter.Requests()
		if requestsContain(requests, note) {
			return true, ""
		}
		return false, fmt.Sprintf("%d provider request(s), %d watch notice(s) queued", len(requests), queuedWatchNotices(t, fixture.child.sess))
	})

	// And it arrived while the watched command was still running: that is the
	// live-command window the finding is about.
	aliveRun, _, _ := fixture.child.sess.jobManager.RecordForRead(fixture.shellJobID)
	alive := aliveRun != nil
	if !alive {
		t.Fatal("the watched command had already exited: this proof needs the notice delivered while it was still running")
	}
}

func TestDelegateResourceRuntime_ColdIdleUsesCommittedConfigTemplatesAndToolCeiling(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()
	reservation, err := root.delegateController.ReserveStart(rootDelegateActor(root.id), fixture.delegateID)
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	started, err := root.delegateController.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	defer func() {
		_, _ = root.delegateController.FailCommittedRestart(started.lease, delegatePermanentStartFailure(errors.New("test complete"), "construction_failed"))
	}()
	sub, restored, err := (delegateRuntime{owner: root}).restoreIdle(started)
	if err != nil {
		t.Fatalf("restoreIdle: %v", err)
	}
	if !restored {
		t.Fatal("cold idle delegate was reported retained")
	}
	defer sub.sess.discardRestoredCandidate()
	if sub.sess.cfg.MaxToolRoundsPerInput != 17 || sub.sess.cfg.ReasoningEffort != "high" {
		t.Fatalf("restored config = rounds:%d effort:%q", sub.sess.cfg.MaxToolRoundsPerInput, sub.sess.cfg.ReasoningEffort)
	}
	if got := sub.sess.reg.RegisteredNames(); len(got) != 1 || !got["communicate"] {
		t.Fatalf("restored tools = %#v, want committed ceiling", got)
	}
	tasks := sub.sess.getOrCreateTaskStore().View()
	if len(tasks) != 1 || tasks[0].Description != "Frozen workflow" || tasks[0].Prompt != "Use committed workflow" {
		t.Fatalf("restored tasks = %#v", tasks)
	}
	if got := len(fixture.adapter.Requests()); got != 0 {
		t.Fatalf("provider requests during cold construction = %d", got)
	}
}

func TestDelegateResourceRuntime_ColdIdleInheritsLiveLifetimeContext(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()
	owner, cancelOwner := context.WithCancel(context.Background())
	root.cfg.LifetimeContext = owner
	reservation, err := root.delegateController.ReserveStart(rootDelegateActor(root.id), fixture.delegateID)
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	started, err := root.delegateController.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	defer func() {
		_, _ = root.delegateController.FailCommittedRestart(started.lease, delegatePermanentStartFailure(errors.New("test complete"), "construction_failed"))
	}()
	sub, restored, err := (delegateRuntime{owner: root}).restoreIdle(started)
	if err != nil {
		t.Fatalf("restoreIdle: %v", err)
	}
	if !restored {
		t.Fatal("cold idle delegate was reported retained")
	}
	defer sub.sess.discardRestoredCandidate()

	cancelOwner()
	select {
	case <-sub.sess.sessionCtx.Done():
	default:
		t.Fatal("restored stable delegate outlived the live parent lifetime context")
	}
}

func TestDelegateResourceRuntime_ColdIdleReusesExactSharedRootTaskStore(t *testing.T) {
	fixture := newColdDelegateFixture(t, "root")
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()
	want := root.getOrCreateTaskStore()
	reservation, err := root.delegateController.ReserveStart(rootDelegateActor(root.id), fixture.delegateID)
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	started, err := root.delegateController.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	defer func() {
		_, _ = root.delegateController.FailCommittedRestart(started.lease, delegatePermanentStartFailure(errors.New("test complete"), "construction_failed"))
	}()
	sub, _, err := (delegateRuntime{owner: root}).restoreIdle(started)
	if err != nil {
		t.Fatalf("restoreIdle: %v", err)
	}
	defer sub.sess.discardRestoredCandidate()
	if got := sub.sess.getOrCreateTaskStore(); got != want {
		t.Fatalf("shared TaskStore pointer = %p, want exact root pointer %p", got, want)
	}
	if !reflect.DeepEqual(sub.sess.getOrCreateTaskStore().View(), want.View()) {
		t.Fatal("shared TaskStore history forked")
	}
}

func TestDelegateResourceRuntime_ColdIdleUnavailableAncestorStoreFailsClosedProviderFree(t *testing.T) {
	fixture := newColdDelegateFixture(t, "missing-owner")
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()
	reservation, err := root.delegateController.ReserveStart(rootDelegateActor(root.id), fixture.delegateID)
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	started, err := root.delegateController.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	defer func() {
		_, _ = root.delegateController.FailCommittedRestart(started.lease, delegatePermanentStartFailure(errors.New("test complete"), "construction_failed"))
	}()
	if _, _, err := (delegateRuntime{owner: root}).restoreIdle(started); err == nil {
		t.Fatal("missing shared task-store owner was accepted")
	}
	if got := len(fixture.adapter.Requests()); got != 0 {
		t.Fatalf("provider requests after failed owner resolution = %d", got)
	}
	if _, err := os.Stat(filepath.Join(fixture.stateDir, "tasks", "missing-owner.json")); !os.IsNotExist(err) {
		t.Fatalf("missing owner task history was forked: %v", err)
	}
}
