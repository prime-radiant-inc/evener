package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// A Stop and a message queued behind it collide in an ordinary way, and the
// message has to survive it.
//
// WireState reports processing for an idle session whenever work is pending --
// a non-empty input queue counts -- so a Stop is accepted with no turn running,
// writes a fence naming the empty turn, and cancels nothing. Three things have
// to hold through that: the queue head is not claimed into a turn that is
// already dying, a claim that never incorporated its input is returned rather
// than settled, and ActiveTurnID is left empty. A turn id stranded there keeps
// every steer and every turn of the daemon's own waiting for the life of the
// process.

// queueOneMutation durably queues a client mutation, the way a client's
// turn/queue does, and returns its id.
func queueOneMutation(t *testing.T, sess *Session, clientMutationID, text string) {
	t.Helper()
	if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: clientMutationID,
		Input:            []appwire.InputItem{{Type: "text", Text: text}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationQueue(%q): %v", clientMutationID, err)
	}
}

// TestClaimedQueuedTurnIsReturnedWhenItNeverRan covers the seam where a queued
// message can be lost. The drain loop claims the queue head, then
// processOneInput returns before incorporating anything -- a cancelled context
// is the ordinary way, and a Stop is what cancels it. The completion call that
// follows must return the claim, because the entry is already out of the input
// queue and the only other recovery for this state runs at startup.
func TestClaimedQueuedTurnIsReturnedWhenItNeverRan(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()

	queueOneMutation(t, sess, "queue-behind-stop", "please still run me")

	claimed := sess.popQueueHead()
	if claimed.ClientMutationID != "queue-behind-stop" {
		t.Fatalf("popQueueHead claimed %#v, want the queued message", claimed)
	}
	if got := sess.clientMutations.Snapshot().ActiveTurnID; got == "" {
		t.Fatal("the claim did not take an ActiveTurnID; this test is not in the state it means to be")
	}

	// The turn never incorporated its input. This is the call the drain loop
	// makes next, unconditionally, at session_lifecycle.go:653. Returning the
	// claim finalizes no fence, so it must not report a Stop settling the turn.
	stopFinalized, err := sess.completeClientMutationTurnWithState("queue-behind-stop", "terminal")
	if err != nil {
		t.Fatalf("completeClientMutationTurnWithState: %v", err)
	}
	if stopFinalized {
		t.Fatal("returning a claimed queued turn reported a Stop-finalized fence; there was no fence to finalize")
	}

	snapshot := sess.clientMutations.Snapshot()
	if len(snapshot.InputQueue) != 1 || snapshot.InputQueue[0].ClientMutationID != "queue-behind-stop" {
		t.Fatalf("the message did not return to the queue: %#v", snapshot.InputQueue)
	}
	if record := snapshot.Journal["queue-behind-stop"]; record.OperationState == mutationstore.OperationTerminal {
		t.Fatalf("a message that never ran was settled as terminal: %#v", record)
	}

	// And the stop must not strand a turn id: nothing would ever clear one that
	// names a turn that will never run.
	if got := snapshot.ActiveTurnID; got != "" {
		t.Fatalf("ActiveTurnID after the unrun turn = %q, want empty; a stranded id wedges every later turn/start", got)
	}
	if _, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "start-after-stop",
		Input:            []appwire.InputItem{{Type: "text", Text: "next turn"}},
	}); err != nil {
		t.Fatalf("turn/start after the unrun turn: %v", err)
	}

	// Durably back is not enough: queueDepth, QueuePreview and WireState all
	// read the process-local queue, and wakeForPendingQueuedInput gates on that
	// same depth. A message restored only in the snapshot is invisible in the
	// queue strip and cannot wake the session that owes it a turn.
	if got := sess.queueDepth(); got != 1 {
		t.Fatalf("QueueDepth after the return = %d, want 1; the runtime queue is stale", got)
	}
	if preview := sess.QueuePreview(); len(preview) != 1 || preview[0] != "please still run me" {
		t.Fatalf("QueuePreview after the return = %#v, want the returned message", preview)
	}
}

// TestStopIsHonestAboutAQueuedMessage covers the state the user is actually
// looking at: no turn is running, but a queued message keeps WireState
// reporting processing, so Stop is on screen. Accepting the Stop is right --
// refusing while the UI says "working" is the failure the session-scoped rule
// exists to prevent -- but it must not cost the queued message.
func TestStopIsHonestAboutAQueuedMessage(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()

	queueOneMutation(t, sess, "queue-behind-stop", "please still run me")

	if got := sess.clientMutations.Snapshot().ActiveTurnID; got != "" {
		t.Fatalf("ActiveTurnID before the stop = %q, want empty (no turn running)", got)
	}
	if got := sess.WireState(); got != string(SessionProcessing) {
		t.Fatalf("WireState with a queued message = %q, want %q", got, SessionProcessing)
	}

	if _, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "stop-with-queued-work",
	}, func() {}); err != nil {
		t.Fatalf("stop: %v", err)
	}

	snapshot := sess.clientMutations.Snapshot()
	if len(snapshot.InputQueue) != 1 {
		t.Fatalf("the stop consumed the queued message: queue=%#v", snapshot.InputQueue)
	}
	if snapshot.InterruptFence != nil {
		t.Fatalf("the stop left a fence behind: %#v", snapshot.InterruptFence)
	}
	if snapshot.ActiveTurnID != "" {
		t.Fatalf("ActiveTurnID after the stop = %q, want empty", snapshot.ActiveTurnID)
	}
}

// stopHoldAdapter is the model seam for the mid-turn Stop tests. Its first
// call blocks until its context is cancelled, which is how a turn is held
// mid-model-round for a Stop to land on. Any later call is a follow-on turn
// the Stop should have prevented; it parks on releaseFollowOn so the test can
// observe the Stop RPC blocked behind it rather than racing its completion.
type stopHoldAdapter struct {
	mu               sync.Mutex
	calls            int
	firstCallRunning chan struct{}
	releaseFollowOn  chan struct{}
}

func newStopHoldAdapter() *stopHoldAdapter {
	return &stopHoldAdapter{
		firstCallRunning: make(chan struct{}),
		releaseFollowOn:  make(chan struct{}),
	}
}

func (a *stopHoldAdapter) Name() string { return "openai" }

func (a *stopHoldAdapter) Calls() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls
}

func (a *stopHoldAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	a.mu.Lock()
	a.calls++
	n := a.calls
	a.mu.Unlock()
	if n == 1 {
		close(a.firstCallRunning)
		<-ctx.Done()
		return llm.Response{}, ctx.Err()
	}
	select {
	case <-a.releaseFollowOn:
	case <-ctx.Done():
		return llm.Response{}, ctx.Err()
	}
	return llm.Response{Provider: "openai", Model: req.Model, Message: llm.Assistant("done")}, nil
}

func (a *stopHoldAdapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	_ = ctx
	_ = req
	return nil, llm.ErrStreamUnsupported
}

// TestStopOnMidTurnMutationParksTheQueuedMessage is the wms7 ruling for a Stop
// that cancels a running client-mutation turn with another message queued
// behind it: the interrupted turn settles, the queued message stays on the
// queue, nothing auto-starts, and the Stop RPC returns as soon as the
// interrupted turn is settled.
//
// The wiring mirrors cmd/evener/serve.go's processMessage: a per-turn context
// marked WithQueuedInputDrainOnInterruptHandler, a mutation runner whose
// cancel+done pair backs the Stop's cancelAndWait, and a nextTurnCtx factory
// that re-arms the runner for a drained turn. Before the fix, the drain loop
// completed the cancelled turn (finalizing the interrupt fence) and then
// drained the queue head anyway: the queued message ran as a follow-on turn
// under the Stop's own chain, and the Stop RPC blocked until that whole turn
// finished.
func TestStopOnMidTurnMutationParksTheQueuedMessage(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	adapter := newStopHoldAdapter()
	sess := newSession(t,
		withAdapter(adapter),
		withDir(dir),
		withConfig(SessionConfig{
			MaxSubagentDepth: 1,
			StateDir:         dir,
			testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
		}),
	)

	// The daemon's queued-input wake, installed before anything is queued so the
	// installation itself does not fire it. The accept-time wake below counts
	// once; the Stop must not add to it ("nothing auto-starts").
	var wakeMu sync.Mutex
	wakes := 0
	sess.SetPendingUserInputWakeFunc(func() {
		wakeMu.Lock()
		wakes++
		wakeMu.Unlock()
	})
	countWakes := func() int {
		wakeMu.Lock()
		defer wakeMu.Unlock()
		return wakes
	}

	// serve.go:662-673's mutation-runner wiring, verbatim in shape. The root
	// context stands in for the daemon's serve context: alive for the whole
	// test, which is what makes the interrupt drainable at all.
	root := t.Context()
	runnerDone := make(chan struct{})
	var runnerMu sync.Mutex
	var runnerCancel context.CancelFunc
	setRunner := func(cancel context.CancelFunc) {
		runnerMu.Lock()
		runnerCancel = cancel
		runnerMu.Unlock()
	}
	cancelAndWaitMutationRunner := func() {
		runnerMu.Lock()
		cancel := runnerCancel
		runnerMu.Unlock()
		if cancel != nil {
			cancel()
		}
		<-runnerDone
	}
	var nextTurnCtx func(context.Context) (context.Context, context.CancelFunc)
	nextTurnCtx = func(rootCtx context.Context) (context.Context, context.CancelFunc) {
		drainCtx, cancelDrain := context.WithCancel(rootCtx)
		drainCtx = WithQueuedInputDrainOnInterruptHandler(drainCtx, rootCtx, nextTurnCtx)
		setRunner(cancelDrain)
		return drainCtx, cancelDrain
	}
	turnCtx, cancelTurn := context.WithCancel(root)
	defer cancelTurn()
	turnCtx = WithQueuedInputDrainOnInterruptHandler(turnCtx, root, nextTurnCtx)
	setRunner(cancelTurn)

	started, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "turn-one",
		Input:            []appwire.InputItem{{Type: "text", Text: "first message"}},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	runnerErr := make(chan error, 1)
	go func() {
		defer close(runnerDone)
		_, _, err := sess.ProcessClientMutationStart(turnCtx, nil)
		runnerErr <- err
	}()
	<-adapter.firstCallRunning

	// The collision: a second message queued while turn one is mid-model-call.
	queueOneMutation(t, sess, "queued-behind-stop", "run me later")
	wakesBeforeStop := countWakes()

	stopDone := make(chan struct{})
	var stopResponse appwire.TurnInterruptResponse
	var stopErr error
	go func() {
		defer close(stopDone)
		stopResponse, stopErr = sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
			ClientMutationID: "stop-mid-turn",
		}, cancelAndWaitMutationRunner)
	}()
	select {
	case <-stopDone:
	case <-time.After(30 * time.Second):
		// The Stop is stuck behind a follow-on turn. Unstick it so the runner
		// and the RPC can finish; the failure is already proven.
		close(adapter.releaseFollowOn)
		<-stopDone
		t.Fatal("Stop did not return once the interrupted turn settled; it waited out a follow-on turn run from the drain loop")
	}
	if stopErr != nil {
		t.Fatalf("InterruptClientMutation: %v", stopErr)
	}
	if stopResponse.Receipt.Disposition != appwire.MutationDispositionApplied ||
		stopResponse.Receipt.TurnID != started.Turn.ID {
		t.Fatalf("stop receipt = %#v, want applied against turn %q", stopResponse.Receipt, started.Turn.ID)
	}
	<-runnerDone
	if err := <-runnerErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted turn returned %v, want its own cancellation", err)
	}

	// No second model call: the queued message did not run under the Stop's
	// chain, and nothing auto-started it afterwards.
	if got := adapter.Calls(); got != 1 {
		t.Fatalf("model calls after the stop = %d, want 1; the drain loop ran the queued message the user just stopped", got)
	}
	if got := countWakes(); got != wakesBeforeStop {
		t.Fatalf("queued-input wakes across the stop went %d -> %d; the stop armed an auto-start for the parked message", wakesBeforeStop, got)
	}

	// The queued message is still on the queue, durably and process-locally,
	// with its accepted (not settled, not claimed) state intact.
	snapshot := sess.clientMutations.Snapshot()
	if len(snapshot.InputQueue) != 1 || snapshot.InputQueue[0].ClientMutationID != "queued-behind-stop" {
		t.Fatalf("durable queue after the stop = %#v, want the queued message parked", snapshot.InputQueue)
	}
	queuedRecord := snapshot.Journal["queued-behind-stop"]
	if queuedRecord.OperationState == mutationstore.OperationTerminal || queuedRecord.ExecutionState != "accepted" {
		t.Fatalf("queued message record after the stop = %#v, want accepted and not terminal", queuedRecord)
	}
	if got := sess.queueDepth(); got != 1 {
		t.Fatalf("QueueDepth after the stop = %d, want 1", got)
	}

	// The interrupted turn settled, and settled clean: fence finalized, no
	// stranded turn id.
	turnOne := snapshot.Journal["turn-one"]
	if turnOne.OperationState != mutationstore.OperationTerminal || turnOne.ExecutionState != "interrupted" {
		t.Fatalf("interrupted turn record = %#v, want terminal interrupted", turnOne)
	}
	if snapshot.InterruptFence != nil {
		t.Fatalf("the stop left a fence behind: %#v", snapshot.InterruptFence)
	}
	if snapshot.ActiveTurnID != "" {
		t.Fatalf("ActiveTurnID after the stop = %q, want empty", snapshot.ActiveTurnID)
	}
}

// TestQueueClaimRespectsAPendingInterruptFence is the narrower invariant the
// loss above depends on. AcceptClientMutationStart and claimClientMutationStart
// both refuse while an interrupt is pending; popQueueHead did not, so a Stop
// that had been accepted but not yet finalized could still have the queue head
// claimed out from under it.
func TestQueueClaimRespectsAPendingInterruptFence(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()

	queueOneMutation(t, sess, "queued-under-fence", "do not claim me yet")
	armTestInterruptFence(t, sess, "interrupt-in-flight")

	if claimed := sess.popQueueHead(); claimed.ClientMutationID != "" {
		t.Fatalf("popQueueHead claimed %q while an interrupt was pending", claimed.ClientMutationID)
	}
	snapshot := sess.clientMutations.Snapshot()
	if len(snapshot.InputQueue) != 1 {
		t.Fatalf("input queue depth = %d, want the message still queued", len(snapshot.InputQueue))
	}
	if snapshot.ActiveTurnID != "" {
		t.Fatalf("a refused claim still set ActiveTurnID = %q", snapshot.ActiveTurnID)
	}
}

// TestStopCancelsTheTurnAndKeepsUserWorkDurable pins the two halves of a Stop
// that must not regress: it actually cancels the running turn, and work the
// user already gave the session survives it durably.
//
// The steering case is the one no other test covers. A steer not yet injected
// stays durable and is still DELIVERED -- a Stop with pending steering
// restarts, and that stays true until kata 1k3m gives a parked steer somewhere
// to surface. A restart the user can stop again beats text they cannot get
// back: the rejected designs moved the user's words out of durable server
// storage and then failed to keep them safe. Queued messages, the other
// user-authored rail, park instead (kata wms7,
// TestStopParksTheQueueAgainstBothRestartRails).
func TestStopCancelsTheTurnAndKeepsUserWorkDurable(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()

	// A turn that is genuinely running: claimed AND incorporated, so it is past
	// the pre-turn window and into the shape a user watches a model work in.
	turnID := runningStartTurn(t, sess, "running-turn", "do the thing")

	// The user steers it, and the steer has not been injected yet -- injection
	// happens at a round boundary, so this is the state during any long tool
	// call.
	if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-mid-round",
		Input:            []appwire.InputItem{{Type: "text", Text: "actually do it this way"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	if !sess.hasPendingUserSteering() {
		t.Fatal("the steer did not land as pending user steering; this test is not in the state it means to be")
	}

	cancels := 0
	response, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "stop-over-pending-steering",
	}, func() { cancels++ })
	if err != nil {
		t.Fatalf("Stop with a steer in flight was refused: %v", err)
	}

	// Half one: Stop cancelled. Reaching the cancel callback is the whole of
	// "Stop works" at this layer -- a Stop that returns Applied without getting
	// here is the lie kata 2f41 and vewa were both about.
	if cancels != 1 {
		t.Fatalf("Stop cancelled %d times, want exactly 1: it reported success without stopping the turn", cancels)
	}
	if response.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("Stop disposition = %q, want %q", response.Receipt.Disposition, appwire.MutationDispositionApplied)
	}
	if response.Receipt.TurnID != turnID {
		t.Fatalf("Stop receipt turn = %q, want the running turn %q", response.Receipt.TurnID, turnID)
	}

	// Half two: the user's words survived it. This is the property the rejected
	// designs broke -- both took the text out of durable storage and lost it, in
	// the composer's unpersisted draft, on a TUI with nowhere to put it, or by
	// nulling the journal payload.
	if !sess.hasPendingUserSteering() {
		t.Fatal("the Stop consumed the user's steering: they typed it, it never reached the model, and it is gone")
	}
}

// TestStopKeepsAQueuedMessageDurable covers the queued-message rail of the
// same promise: Stop cancels, and the message stays durably on the queue --
// parked, visible in the queue strip, payload intact -- until the user asks
// for it to run (kata wms7).
func TestStopKeepsAQueuedMessageDurable(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()

	runningStartTurn(t, sess, "running-turn", "do the thing")
	queueOneMutation(t, sess, "queued-behind", "and then this")

	cancels := 0
	if _, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "stop-over-queued",
	}, func() { cancels++ }); err != nil {
		t.Fatalf("Stop with a queued message was refused: %v", err)
	}
	if cancels != 1 {
		t.Fatalf("Stop cancelled %d times, want exactly 1", cancels)
	}
	if got := sess.queueDepth(); got != 1 {
		t.Fatalf("QueueDepth after the Stop = %d, want 1: the queued message was consumed rather than kept for delivery", got)
	}
	snapshot := sess.clientMutations.Snapshot()
	if len(snapshot.InputQueue) != 1 {
		t.Fatalf("durable input queue after the Stop = %#v, want the message still there", snapshot.InputQueue)
	}
	// And its payload is intact, which is what makes "durable" true rather than
	// merely "present": the rejected design nulled this while claiming the
	// journal was a backstop.
	if record := snapshot.Journal["queued-behind"]; len(record.Payload) == 0 {
		t.Fatalf("the queued message's payload was cleared: %#v", record)
	}
}

// TestCompletingAClaimedTurnReportsTheStopThatEndedIt closes the hole 91810a3be
// left: it taught the drain loop to park the queue head when a Stop ended the
// turn, and completeClientMutationTurnWithState reports that fact -- but only
// from its INCORPORATED branch.
//
// A turn claimed out of the queue and stopped during its PRE-TURN WORK never
// reaches that branch. It takes the earlier claimed-and-unrun path, which
// returns the entry to the queue and returns immediately, so the completion
// reported false, the drain loop heard "a bare host cancellation", and it ran
// the very message the user had just stopped. That is the turn-boundary half of
// wms7, and it is the same ruling as the mid-turn half: nothing auto-starts.
//
// The fence is still visible from the claimed branch -- the interrupt finalizes
// it AFTER the completion returns -- so the branch can report it without
// finalizing anything. That asymmetry is the whole fix.
func TestCompletingAClaimedTurnReportsTheStopThatEndedIt(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()

	queueOneMutation(t, sess, "queued-then-stopped", "run me only when I say so")
	claimed := sess.popQueueHead()
	if claimed.ClientMutationID != "queued-then-stopped" {
		t.Fatalf("popQueueHead claimed %#v, want the queued message", claimed)
	}

	// The state a Stop leaves between acceptance and the runner's completion: a
	// fence naming the turn the drain loop just claimed.
	if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.InterruptFence = &mutationstore.InterruptFence{
			ClientMutationID: "stop-at-the-boundary",
			ExpectedTurnID:   claimed.StableTurnID,
		}
		return nil
	}); err != nil {
		t.Fatalf("arm the fence: %v", err)
	}

	stopFinalized, err := sess.completeClientMutationTurnWithState("queued-then-stopped", "terminal")
	if err != nil {
		t.Fatalf("completeClientMutationTurnWithState: %v", err)
	}
	if !stopFinalized {
		t.Fatal("the completion did not report the Stop that ended this turn, so the drain loop will run the message the user stopped (wms7's turn-boundary half)")
	}

	// And the message is still the user's: back on the queue, payload intact,
	// exactly as the mid-turn ruling leaves it.
	snapshot := sess.clientMutations.Snapshot()
	if len(snapshot.InputQueue) != 1 || snapshot.InputQueue[0].ClientMutationID != "queued-then-stopped" {
		t.Fatalf("the stopped message is not back on the queue: %#v", snapshot.InputQueue)
	}
	if record := snapshot.Journal["queued-then-stopped"]; len(record.Payload) == 0 {
		t.Fatalf("the returned message lost its payload: %#v", record)
	}
}

// A host cancellation is NOT a Stop, and must still drain. This is the other
// direction of the same predicate: without it the fix above would park the queue
// on every cancelled claim, which is the behaviour PR #74 deliberately built
// (TestDrainableInterruptClaimsQueueHeadInOneDurableTransition).
func TestCompletingAClaimedTurnReportsNoStopWhenNothingStoppedIt(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()

	queueOneMutation(t, sess, "queued-then-cancelled", "host cancelled me")
	if claimed := sess.popQueueHead(); claimed.ClientMutationID != "queued-then-cancelled" {
		t.Fatalf("popQueueHead claimed %#v", claimed)
	}

	stopFinalized, err := sess.completeClientMutationTurnWithState("queued-then-cancelled", "terminal")
	if err != nil {
		t.Fatalf("completeClientMutationTurnWithState: %v", err)
	}
	if stopFinalized {
		t.Fatal("a completion with no interrupt fence reported a Stop, so a bare host cancellation would park the queue instead of draining it")
	}
}

func TestStopParksTheQueueAgainstBothRestartRails(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()

	runningStartTurn(t, sess, "running-turn", "do the thing")
	queueOneMutation(t, sess, "queued-behind", "and then this")

	if _, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "stop-over-queued",
	}, func() {}); err != nil {
		t.Fatalf("stop: %v", err)
	}

	// popQueueHead is the single claim gate for BOTH rails that restart a
	// session: the drain loop in processOneInput, and ProcessPendingUserInput
	// behind the queued-input wake. Refusing here closes both.
	if claimed := sess.popQueueHead(); claimed.ClientMutationID != "" {
		t.Fatalf("the queue head was claimed after a Stop (%q): the message the user stopped will run", claimed.ClientMutationID)
	}
	// The SECOND return is "did a turn run"; the first is that turn's output
	// text, which an adapter may legitimately leave empty.
	if _, ranTurn, err := sess.ProcessPendingUserInput(context.Background(), nil); err != nil || ranTurn {
		t.Fatalf("ProcessPendingUserInput ran work after a Stop: ranTurn=%v err=%v", ranTurn, err)
	}
	// And the message is still the user's.
	if got := sess.queueDepth(); got != 1 {
		t.Fatalf("QueueDepth after the Stop = %d, want 1: parking must not cost the message", got)
	}
}

func TestAParkedQueueDoesNotMakeTheSessionLookBusy(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()

	queueOneMutation(t, sess, "queued-behind", "and then this")
	// A queue with no Stop IS pending work: something will drain it.
	if got := sess.WireState(); got != string(SessionProcessing) {
		t.Fatalf("WireState with a live queue = %q, want %q", got, SessionProcessing)
	}

	if _, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "stop-over-queued",
	}, func() {}); err != nil {
		t.Fatalf("stop: %v", err)
	}

	// Parked, so nothing will drain it, so claiming to be working is a lie --
	// and it is the lie that leaves a Stop button on screen doing nothing.
	if got := sess.WireState(); got == string(SessionProcessing) {
		t.Fatalf("WireState over a parked queue = %q: the composer keeps showing a busy session with a Stop that cannot help", got)
	}
	// The strip must still show the message.
	if got := sess.queueDepth(); got != 1 {
		t.Fatalf("QueueDepth = %d, want 1: the queue strip has nothing to show", got)
	}
}

func TestSendingAgainReleasesTheParkedQueue(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		release func(t *testing.T, sess *Session)
	}{
		{"turn/start", func(t *testing.T, sess *Session) {
			if _, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
				ClientMutationID: "next-turn",
				Input:            []appwire.InputItem{{Type: "text", Text: "carry on"}},
			}); err != nil {
				t.Fatalf("turn/start: %v", err)
			}
		}},
		// A user who queues another message has re-engaged. Without this the
		// hold is sticky: a message queued after the Stop inherits it and is
		// parked forever, with the session reporting idle and nothing saying why.
		{"turn/queue", func(t *testing.T, sess *Session) {
			queueOneMutation(t, sess, "one-more", "and this too")
		}},
		// A steer is the user speaking again too (lifecycle ruling 2026-11-09,
		// issue #191): it re-engages the held turn, so the parked message must
		// not stay parked behind the Stop.
		{"turn/steer", func(t *testing.T, sess *Session) {
			if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
				ClientMutationID: "steer-after-stop",
				Input:            []appwire.InputItem{{Type: "text", Text: "do this instead"}},
			}); err != nil {
				t.Fatalf("turn/steer: %v", err)
			}
		}},
		// Draining and promoting are the queue-strip's own "run this now"
		// gestures. Each gets its own table entry because each clear is an
		// independent edit an implementer can forget: without these two cases,
		// reverting either clear leaves the whole suite green while a promoted
		// message strands its siblings parked forever.
		{"turn/drainAsSteer", func(t *testing.T, sess *Session) {
			revision := sess.clientMutations.Snapshot().QueueRevision
			if _, err := sess.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{
				ClientMutationID:      "drain-after-stop",
				ExpectedQueueRevision: revision,
			}); err != nil {
				t.Fatalf("turn/drainAsSteer: %v", err)
			}
		}},
		{"turn/promoteQueuedAsSteer", func(t *testing.T, sess *Session) {
			if _, err := sess.AcceptClientMutationPromoteQueuedAsSteer(appwire.TurnPromoteQueuedAsSteerParams{
				ClientMutationID: "promote-after-stop",
				Index:            0,
			}); err != nil {
				t.Fatalf("turn/promoteQueuedAsSteer: %v", err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess := newQueuePersistTestSession(t, t.TempDir())
			defer sess.Close()

			queueOneMutation(t, sess, "queued-behind", "and then this")
			if _, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
				ClientMutationID: "stop-over-queued",
			}, func() {}); err != nil {
				t.Fatalf("stop: %v", err)
			}
			if !sess.clientMutations.Committed().QueueHeld {
				t.Fatal("the Stop did not park the queue; this test is not in the state it means to be")
			}

			tc.release(t, sess)

			if sess.clientMutations.Committed().QueueHeld {
				t.Fatalf("%s left the queue parked: the user asked for work to run and it will not", tc.name)
			}
		})
	}
}

// The clear must sit BELOW every rejection check. executeAtomic commits a
// rejected record, so a clear above them unparks the queue on a request the
// daemon refused -- and the next wake then runs the message the user stopped.
func TestARejectedPromoteLeavesTheQueueParked(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()

	queueOneMutation(t, sess, "queued-behind", "and then this")
	if _, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "stop-over-queued",
	}, func() {}); err != nil {
		t.Fatalf("stop: %v", err)
	}

	// A promote naming an entry id the queue no longer has: the ordinary
	// "the queue changed under you" CAS refusal the token exists for.
	if _, err := sess.AcceptClientMutationPromoteQueuedAsSteer(appwire.TurnPromoteQueuedAsSteerParams{
		ClientMutationID: "promote-stale",
		Index:            0,
		ExpectedEntryID:  "queue_does_not_exist",
	}); err == nil {
		t.Fatal("the stale promote was accepted; this test needs a refusal to be meaningful")
	}
	if !sess.clientMutations.Committed().QueueHeld {
		t.Fatal("a REJECTED promote unparked the queue, so the next wake runs the message the user stopped")
	}
}

func TestQueueHeldIsReadableWithoutCloningTheSnapshot(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()
	if err := sess.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}

	if sess.clientMutations.Committed().QueueHeld {
		t.Fatal("a fresh store reports the queue held")
	}
	if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.QueueHeld = true
		return nil
	}); err != nil {
		t.Fatalf("mutate: %v", err)
	}
	if !sess.clientMutations.Committed().QueueHeld {
		t.Fatal("queueHeld did not see the durable flag")
	}
}

func newQueueEditSession(t *testing.T, messages ...string) *Session {
	t.Helper()
	sess := newQueueSession(t, t.TempDir(), SessionConfig{testOnly: sharingHostProbe(testConfig{})})
	t.Cleanup(func() { sess.Close() })
	enqueueTexts(t, sess, messages...)
	return sess
}

func closeAndReadLastQueueChange(t *testing.T, sess *Session) events.QueueChangedData {
	t.Helper()
	sess.Close()
	var last *events.QueueChangedData
	for ev := range sess.Events() {
		if d, ok := ev.Data.(events.QueueChangedData); ok {
			last = &d
		}
	}
	if last == nil {
		t.Fatal("expected at least one QueueChanged event")
	}
	return *last
}

func TestSession_PromoteQueuedAsSteer_RemovesOnlyThatEntry(t *testing.T) {
	t.Parallel()
	sess := newQueueEditSession(t, "alpha", "bravo", "charlie")
	markProcessing(sess)

	if err := sess.PromoteQueuedAsSteer(context.Background(), 1, ""); err != nil {
		t.Fatalf("PromoteQueuedAsSteer: %v", err)
	}

	// The other queued messages stay queued, in order.
	preview := sess.QueuePreview()
	if len(preview) != 2 || preview[0] != "alpha" || preview[1] != "charlie" {
		t.Fatalf("QueuePreview after promote: got %#v, want [alpha charlie]", preview)
	}

	// The promoted message — and only it — lands on the steering queue.
	sess.mu.Lock()
	var steering []string
	for _, m := range sess.inbox.SteeringSnapshot() {
		steering = append(steering, m.Text)
	}
	sess.mu.Unlock()
	if len(steering) != 1 || steering[0] != "bravo" {
		t.Fatalf("steeringQueue after promote: got %#v, want [bravo]", steering)
	}
}

func TestSession_PromoteQueuedAsSteer_MarksUserSource(t *testing.T) {
	t.Parallel()
	s := &Session{state: SessionProcessing}
	if err := s.Enqueue(context.Background(), "human queued text"); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if err := s.PromoteQueuedAsSteer(context.Background(), 0, ""); err != nil {
		t.Fatalf("PromoteQueuedAsSteer: %v", err)
	}
	got := s.drainSteeringForTurn()
	if len(got) != 1 {
		t.Fatalf("drained = %d, want 1", len(got))
	}
	if got[0].Source != events.SteeringSourceUser {
		t.Fatalf("drained steering Source = %q, want %q", got[0].Source, events.SteeringSourceUser)
	}
	if got[0].Text != "human queued text" {
		t.Fatalf("drained steering Text = %q, want %q", got[0].Text, "human queued text")
	}
}

// TestSession_PromoteQueuedAsSteer_AcceptsIdle covers the contract the wire
// documents for turn/promoteQueuedAsSteer: unlike steer, promote does NOT
// require a turn in flight. A queue a Stop parked still offers the queue
// strip's "run this now" (appwire-client sessionControls gates it on
// canDrainQueue, which admits a parked queue), so an idle promote is accepted
// and the message becomes pending steering for the next turn.
func TestSession_PromoteQueuedAsSteer_AcceptsIdle(t *testing.T) {
	t.Parallel()
	sess := newQueueEditSession(t, "alpha")
	// No turn in flight: the promote is accepted and the queued message leaves
	// the queue for the steering rail rather than being refused.
	if err := sess.PromoteQueuedAsSteer(context.Background(), 0, ""); err != nil {
		t.Fatalf("PromoteQueuedAsSteer idle err=%v, want accepted", err)
	}
	if preview := sess.QueuePreview(); len(preview) != 0 {
		t.Fatalf("QueuePreview after idle promote: got %#v, want []", preview)
	}
	if pending := len(sess.clientMutations.Snapshot().PendingExecutions); pending != 1 {
		t.Fatalf("pending steering after idle promote = %d, want 1", pending)
	}
}

func TestSession_PromoteQueuedAsSteer_IndexOutOfRange(t *testing.T) {
	t.Parallel()
	sess := newQueueEditSession(t, "alpha")
	markProcessing(sess)
	for _, idx := range []int{-1, 1, 42} {
		assertClientMutationConflict(t, sess.PromoteQueuedAsSteer(context.Background(), idx, ""))
	}
	if preview := sess.QueuePreview(); len(preview) != 1 || preview[0] != "alpha" {
		t.Fatalf("QueuePreview after out-of-range promotes: got %#v, want [alpha]", preview)
	}
}

func TestSession_PromoteQueuedAsSteer_EmitsQueueChanged(t *testing.T) {
	t.Parallel()
	sess := newQueueEditSession(t, "alpha", "bravo")
	markProcessing(sess)
	if err := sess.PromoteQueuedAsSteer(context.Background(), 0, ""); err != nil {
		t.Fatalf("PromoteQueuedAsSteer: %v", err)
	}
	last := closeAndReadLastQueueChange(t, sess)
	if last.Depth != 1 || len(last.Preview) != 1 || last.Preview[0] != "bravo" {
		t.Fatalf("final QueueChanged = %+v, want depth 1 preview [bravo]", last)
	}
}

// The queue head can be consumed while a turn is in flight, so an index that was valid when
// the UI snapshotted the preview may now point at a DIFFERENT queued message.
// The entry id decides: a promote of a consumed message leaves the queue
// untouched, and one of a message that moved finds it.
func TestSession_PromoteQueuedAsSteer_ShiftedIndex(t *testing.T) {
	t.Parallel()
	sess := newQueueEditSession(t, "alpha", "bravo")
	ids := sess.QueueIDs()
	if len(ids) != 2 || ids[0] == "" || ids[1] == "" || ids[0] == ids[1] {
		t.Fatalf("QueueIDs = %#v, want two distinct non-empty ids", ids)
	}
	markProcessing(sess)

	// Simulate the shift: the head (alpha) is consumed into a fresh user
	// turn, so index 0 now holds bravo. A promote carrying alpha's id must
	// not steer bravo into the running turn.
	_ = sess.popQueueHead()
	if err := sess.PromoteQueuedAsSteer(context.Background(), 0, ids[0]); err != nil {
		t.Fatalf("promote of the message that runs: %v", err)
	}
	if preview := sess.QueuePreview(); len(preview) != 1 || preview[0] != "bravo" {
		t.Fatalf("QueuePreview after the promote of a consumed message: got %#v, want [bravo]", preview)
	}
	sess.mu.Lock()
	steeringDepth := len(sess.inbox.SteeringSnapshot())
	sess.mu.Unlock()
	if steeringDepth != 0 {
		t.Fatalf("steeringQueue after the promote of a consumed message: got %d, want 0", steeringDepth)
	}

	// The message that moved is found where it stands now.
	if err := sess.PromoteQueuedAsSteer(context.Background(), 1, ids[1]); err != nil {
		t.Fatalf("PromoteQueuedAsSteer of a message that moved: %v", err)
	}
	if depth := sess.queueDepth(); depth != 0 {
		t.Fatalf("QueueDepth after promote: got %d, want 0", depth)
	}
}

func TestSession_PromoteQueuedAsSteer_QueueChangedCarriesIDs(t *testing.T) {
	t.Parallel()
	sess := newQueueEditSession(t, "alpha")
	markProcessing(sess)
	ids := sess.QueueIDs()
	if err := sess.PromoteQueuedAsSteer(context.Background(), 0, ids[0]); err != nil {
		t.Fatalf("PromoteQueuedAsSteer: %v", err)
	}
	last := closeAndReadLastQueueChange(t, sess)
	if len(last.IDs) != len(last.Preview) {
		t.Fatalf("QueueChanged IDs=%#v misaligned with Preview=%#v", last.IDs, last.Preview)
	}
	// The enqueue-time event carried the minted id.
	if len(last.IDs) != 0 {
		t.Fatalf("final QueueChanged IDs=%#v, want empty after promote", last.IDs)
	}
}

func TestSession_CancelQueued_RemovesOnlyThatEntry(t *testing.T) {
	t.Parallel()
	sess := newQueueEditSession(t, "alpha", "bravo", "charlie")
	markProcessing(sess)

	text, images, err := sess.CancelQueued(context.Background(), 1, "")
	if err != nil {
		t.Fatalf("CancelQueued: %v", err)
	}
	if text != "bravo" || images != 0 {
		t.Fatalf("CancelQueued returned (%q, %d), want (bravo, 0)", text, images)
	}

	// The other queued messages stay queued, in order.
	preview := sess.QueuePreview()
	if len(preview) != 2 || preview[0] != "alpha" || preview[1] != "charlie" {
		t.Fatalf("QueuePreview after cancel: got %#v, want [alpha charlie]", preview)
	}
	texts := sess.QueueTexts()
	if len(texts) != 2 || texts[0] != "alpha" || texts[1] != "charlie" {
		t.Fatalf("QueueTexts after cancel: got %#v, want [alpha charlie]", texts)
	}
}

func TestSession_CancelQueued_WorksWhileIdle(t *testing.T) {
	t.Parallel()
	sess := newQueueEditSession(t, "buffered on idle session")
	// No turn in flight: cancel is still valid — removal needs no in-flight
	// turn to inject into.
	text, _, err := sess.CancelQueued(context.Background(), 0, "")
	if err != nil {
		t.Fatalf("CancelQueued idle: %v", err)
	}
	if text != "buffered on idle session" {
		t.Fatalf("CancelQueued returned %q, want the queued text", text)
	}
	if depth := sess.queueDepth(); depth != 0 {
		t.Fatalf("QueueDepth after cancel: got %d, want 0", depth)
	}
}

func TestSession_CancelQueued_ReturnsFullMultilineText(t *testing.T) {
	t.Parallel()
	full := "first line\nsecond line\nthird line"
	sess := newQueueEditSession(t, full)
	text, _, err := sess.CancelQueued(context.Background(), 0, "")
	if err != nil {
		t.Fatalf("CancelQueued: %v", err)
	}
	if text != full {
		t.Fatalf("CancelQueued text = %q, want the full untruncated message %q", text, full)
	}
}

func TestSession_CancelQueued_ReportsImageCount(t *testing.T) {
	t.Parallel()
	sess := newQueueEditSession(t)
	images := []ImageAttachment{
		{MediaType: "image/png", Data: []byte{1, 2, 3}, Name: "a.png"},
		{MediaType: "image/png", Data: []byte{4, 5, 6}, Name: "b.png"},
	}
	if err := sess.EnqueueWithImages(context.Background(), "look at these", images); err != nil {
		t.Fatalf("EnqueueWithImages: %v", err)
	}
	text, n, err := sess.CancelQueued(context.Background(), 0, "")
	if err != nil {
		t.Fatalf("CancelQueued: %v", err)
	}
	if text != "look at these" || n != 2 {
		t.Fatalf("CancelQueued returned (%q, %d), want (look at these, 2)", text, n)
	}
}

func TestSession_CancelQueued_EmitsQueueChangedWithTexts(t *testing.T) {
	t.Parallel()
	sess := newQueueEditSession(t, "alpha", "bravo")
	if _, _, err := sess.CancelQueued(context.Background(), 0, ""); err != nil {
		t.Fatalf("CancelQueued: %v", err)
	}
	last := closeAndReadLastQueueChange(t, sess)
	if last.Depth != 1 {
		t.Fatalf("QueueChanged depth = %d, want 1", last.Depth)
	}
	if len(last.Texts) != 1 || last.Texts[0] != "bravo" {
		t.Fatalf("QueueChanged Texts = %#v, want [bravo] (full text, FIFO-aligned with Preview)", last.Texts)
	}
	if len(last.IDs) != 1 || last.IDs[0] == "" {
		t.Fatalf("QueueChanged IDs = %#v, want one non-empty id", last.IDs)
	}
}

func TestSession_CancelQueued_IndexOutOfRange(t *testing.T) {
	t.Parallel()
	sess := newQueueEditSession(t, "alpha")
	if _, _, err := sess.CancelQueued(context.Background(), 5, ""); err == nil {
		t.Fatal("CancelQueued out-of-range: expected error, got nil")
	}
	if _, _, err := sess.CancelQueued(context.Background(), -1, ""); err == nil {
		t.Fatal("CancelQueued negative index: expected error, got nil")
	}
	if preview := sess.QueuePreview(); len(preview) != 1 || preview[0] != "alpha" {
		t.Fatalf("QueuePreview after rejected cancel: got %#v, want [alpha]", preview)
	}
}

func TestSession_CancelQueued_UnknownExpectedIDLeavesQueueIntact(t *testing.T) {
	t.Parallel()
	sess := newQueueEditSession(t, "alpha", "bravo")
	if _, _, err := sess.CancelQueued(context.Background(), 0, "no-such-entry"); !isClientMutationConflict(err) {
		t.Fatalf("CancelQueued of an unknown entry = %v, want a conflict", err)
	}
	if preview := sess.QueuePreview(); len(preview) != 2 {
		t.Fatalf("QueuePreview after the refusal: got %#v, want both entries intact", preview)
	}
}

func TestSession_CancelQueued_MatchingExpectedIDSucceeds(t *testing.T) {
	t.Parallel()
	sess := newQueueEditSession(t, "alpha", "bravo")
	ids := sess.QueueIDs()
	text, _, err := sess.CancelQueued(context.Background(), 1, ids[1])
	if err != nil {
		t.Fatalf("CancelQueued: %v", err)
	}
	if text != "bravo" {
		t.Fatalf("CancelQueued text = %q, want bravo", text)
	}
	if preview := sess.QueuePreview(); len(preview) != 1 || preview[0] != "alpha" {
		t.Fatalf("QueuePreview after cancel: got %#v, want [alpha]", preview)
	}
}

// TestCovPopSteeringHead_Empty covers popSteeringHead on empty queue.
func TestCovPopSteeringHead_Empty(t *testing.T) {
	t.Parallel()
	s := &Session{}
	message, ok := s.popSteeringHead()
	if ok || !reflect.DeepEqual(message, steeringMessage{}) {
		t.Fatalf("empty pop = (%+v, %v), want zero message and false", message, ok)
	}
}

// TestCovTrySteerEnqueue_EmptyMsg covers empty message + no images.
func TestCovTrySteerEnqueue_EmptyMsg(t *testing.T) {
	t.Parallel()
	s := &Session{}
	if ok, err := s.trySteerEnqueue("", nil, nil, "", ""); err != nil || ok {
		t.Fatal("empty msg + no images should return false")
	}
	if ok, err := s.trySteerEnqueue("  ", nil, nil, "", ""); err != nil || ok {
		t.Fatal("whitespace msg should return false")
	}
}

// TestCovPushQueueHead_Empty covers pushQueueHead: empty text + no images — no-op.
func TestCovPushQueueHead_Empty(t *testing.T) {
	t.Parallel()
	s := &Session{}
	if err := s.pushQueueHead(queuedInput{}); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	if s.inbox.InputDepth() != 0 {
		t.Fatal("empty entry should be no-op")
	}
	s.mu.Unlock()
}

// TestCovPushQueueHead_NoClientMutation covers pushQueueHead without
// a client mutation ID — the direct-input-queue path.
func TestCovPushQueueHead_NoClientMutation(t *testing.T) {
	t.Parallel()
	s := &Session{}
	if err := s.pushQueueHead(queuedInput{ID: "q1", Text: "hello"}); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	if data := s.inbox.QueueChangedData(); data.Depth != 1 || data.Texts[0] != "hello" {
		t.Fatalf("input queue: %+v", data)
	}
	s.mu.Unlock()
}

// Tests for queue persistence: the inbox steeringQueue and inputQueue
// must survive a daemon crash/restart exactly like every other piece of
// session state (Jesse's restart-parity ruling). Before this feature, both
// queues lived only in memory (session.go's own field-grouping comment listed
// them among the mu-guarded in-memory fields) and evaporated silently on any
// crash. Each test below drives the queue through its real public mutator,
// then reconstructs a fresh *Session from the same on-disk state dir via the
// production resume path (RestoreSessionFromMetaWithConfig, exactly what
// `evener serve --resume` calls per cmdutil.ResolveSessionMeta) rather than a
// hand-rolled imitation, and asserts the restored queue matches.

// queuePersistFilePath is the on-disk path the persistence design is expected
// to use, mirroring the task store's <stateDir>/tasks/<id>.json convention
// (agent/task.NewTaskStore) with "queues" as the per-concern subdirectory.
// Asserting the exact path is deliberate (session_identifier_test.go does the
// same for meta.json/transcript.jsonl): the path convention is part of the
// persistence contract, not an implementation detail to paper over.
func queuePersistFilePath(dir, id string) string {
	return filepath.Join(dir, "queues", id+".json")
}

func TestQueuePersist_EnqueueMixedItems_SurvivesRestart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	id := sess.ID()
	ctx := context.Background()

	if err := sess.Enqueue(ctx, "alpha"); err != nil {
		t.Fatalf("Enqueue alpha: %v", err)
	}
	img := ImageAttachment{MediaType: "image/png", Data: []byte("fake-png-bytes"), Name: "shot.png"}
	if err := sess.EnqueueWithImages(ctx, "", []ImageAttachment{img}); err != nil {
		t.Fatalf("Enqueue image-only: %v", err)
	}
	if err := sess.EnqueueWithImages(ctx, "bravo with pic", []ImageAttachment{img}); err != nil {
		t.Fatalf("Enqueue mixed text+image: %v", err)
	}
	// A steering message queued mid-turn (the other queue in scope) must
	// survive restart too, distinctly from the input queue (steer-vs-input
	// classification preserved).
	markProcessing(sess)
	sess.SteerFromUser("mid-turn nudge")

	wantPreview := sess.QueuePreview()
	wantIDs := sess.QueueIDs()
	wantTexts := sess.QueueTexts()
	wantSteering := sess.SteeringQueueSnapshot()
	if len(wantIDs) != 3 {
		t.Fatalf("test setup: QueueIDs = %#v, want 3 entries", wantIDs)
	}
	sess.Close()

	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()

	if got := restored.QueuePreview(); !reflect.DeepEqual(got, wantPreview) {
		t.Fatalf("restored QueuePreview = %#v, want %#v", got, wantPreview)
	}
	if got := restored.QueueIDs(); !reflect.DeepEqual(got, wantIDs) {
		t.Fatalf("restored QueueIDs = %#v, want %#v (order/identity must survive)", got, wantIDs)
	}
	if got := restored.QueueTexts(); !reflect.DeepEqual(got, wantTexts) {
		t.Fatalf("restored QueueTexts = %#v, want %#v", got, wantTexts)
	}
	if got := restored.SteeringQueueSnapshot(); !reflect.DeepEqual(got, wantSteering) {
		t.Fatalf("restored SteeringQueueSnapshot = %#v, want %#v", got, wantSteering)
	}
}

func TestQueuePersist_TaskCompletionMachinePayloadSurvivesRestartToLLM(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	id := sess.ID()
	blockingDelegateIDs := []string{"dlg_opaque_waiter_7Qx"}
	sess.steerTaskCompletion(
		taskReminderAllDoneWhileDelegatesRun("communicate", blockingDelegateIDs),
		blockingDelegateIDs,
	)
	sess.Close()

	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()
	payload := singleTaskCompletionLLMPayload(t, restored)
	if payload.CompletionState != "waiting_for_blocking_delegates" {
		t.Fatalf("restored completion state = %q, want waiting_for_blocking_delegates", payload.CompletionState)
	}
	if !reflect.DeepEqual(payload.BlockingDelegateIDs, blockingDelegateIDs) {
		t.Fatalf("restored blocking delegate IDs = %v, want %v", payload.BlockingDelegateIDs, blockingDelegateIDs)
	}
}

func TestQueuePersist_DaemonAndClientSteeringUseDistinctAuthorities(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	id := sess.ID()

	sess.Steer("<SYSTEM-REMINDER>daemon nudge</SYSTEM-REMINDER>") // Source == "" (system-authored)
	sess.SteerFromUser("please check the tests")                  // Source == user
	if got := sess.SteeringQueueSnapshot(); len(got) != 2 {
		t.Fatalf("test setup: SteeringQueueSnapshot = %#v, want 2 entries before restart", got)
	}
	sess.Close()

	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()

	got := restored.SteeringQueueSnapshot()
	want := []SteeringEntry{
		{Text: "<SYSTEM-REMINDER>daemon nudge</SYSTEM-REMINDER>"},
		{Text: "please check the tests"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("restored SteeringQueueSnapshot = %#v, want %#v", got, want)
	}
}

func TestQueuePersist_ClientSteeringDoesNotTouchLegacyFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	id := sess.ID()
	path := queuePersistFilePath(dir, id)
	defer sess.Close()

	// The legacy file contains daemon-authored steering.
	sess.Steer("<SYSTEM-REMINDER>vision description</SYSTEM-REMINDER>")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read queue file after daemon steer: %v", err)
	}
	infoBefore, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat queue file after user-sourced steer: %v", err)
	}

	sess.SteerFromUser("please check the tests")

	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read queue file after client steer: %v", err)
	}
	infoAfter, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat queue file after client steer: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("legacy queue file changed after client steer:\nbefore=%s\nafter=%s", before, after)
	}
	if !infoBefore.ModTime().Equal(infoAfter.ModTime()) {
		t.Fatalf("legacy queue file mtime changed after client steer: before=%v after=%v", infoBefore.ModTime(), infoAfter.ModTime())
	}
}

func TestQueuePersist_DrainAsSteer_SurvivesRestart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	id := sess.ID()
	ctx := context.Background()

	enqueueTexts(t, sess, "alpha", "bravo")
	markProcessing(sess)
	if err := sess.DrainAsSteer(ctx); err != nil {
		t.Fatalf("DrainAsSteer: %v", err)
	}
	if depth := sess.queueDepth(); depth != 0 {
		t.Fatalf("test setup: QueueDepth after drain = %d, want 0", depth)
	}
	wantSteering := sess.SteeringQueueSnapshot()
	if len(wantSteering) != 1 {
		t.Fatalf("test setup: SteeringQueueSnapshot = %#v, want 1 combined entry", wantSteering)
	}
	sess.Close()

	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()

	if depth := restored.queueDepth(); depth != 0 {
		t.Fatalf("restored QueueDepth = %d, want 0 (drained before restart)", depth)
	}
	if got := restored.SteeringQueueSnapshot(); !reflect.DeepEqual(got, wantSteering) {
		t.Fatalf("restored SteeringQueueSnapshot = %#v, want %#v", got, wantSteering)
	}
}

func TestQueuePersist_PromoteQueuedAsSteer_SurvivesRestart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	id := sess.ID()
	ctx := context.Background()

	enqueueTexts(t, sess, "alpha", "bravo")
	markProcessing(sess)
	ids := sess.QueueIDs()
	if err := sess.PromoteQueuedAsSteer(ctx, 0, ids[0]); err != nil {
		t.Fatalf("PromoteQueuedAsSteer: %v", err)
	}

	wantPreview := sess.QueuePreview()
	wantIDs := sess.QueueIDs()
	wantSteering := sess.SteeringQueueSnapshot()
	if len(wantPreview) != 1 || wantPreview[0] != "bravo" {
		t.Fatalf("test setup: QueuePreview after promote = %#v, want [bravo]", wantPreview)
	}
	sess.Close()

	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()

	if got := restored.QueuePreview(); !reflect.DeepEqual(got, wantPreview) {
		t.Fatalf("restored QueuePreview = %#v, want %#v", got, wantPreview)
	}
	if got := restored.QueueIDs(); !reflect.DeepEqual(got, wantIDs) {
		t.Fatalf("restored QueueIDs = %#v, want %#v", got, wantIDs)
	}
	if got := restored.SteeringQueueSnapshot(); !reflect.DeepEqual(got, wantSteering) {
		t.Fatalf("restored SteeringQueueSnapshot = %#v, want %#v (promoted entry)", got, wantSteering)
	}
}

func TestQueuePersist_CancelQueued_SurvivesRestart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	id := sess.ID()
	ctx := context.Background()

	enqueueTexts(t, sess, "alpha", "bravo")
	ids := sess.QueueIDs()
	if _, _, err := sess.CancelQueued(ctx, 0, ids[0]); err != nil {
		t.Fatalf("CancelQueued: %v", err)
	}

	wantPreview := sess.QueuePreview()
	wantIDs := sess.QueueIDs()
	if len(wantPreview) != 1 || wantPreview[0] != "bravo" {
		t.Fatalf("test setup: QueuePreview after cancel = %#v, want [bravo]", wantPreview)
	}
	sess.Close()

	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()

	if got := restored.QueuePreview(); !reflect.DeepEqual(got, wantPreview) {
		t.Fatalf("restored QueuePreview = %#v, want %#v", got, wantPreview)
	}
	if got := restored.QueueIDs(); !reflect.DeepEqual(got, wantIDs) {
		t.Fatalf("restored QueueIDs = %#v, want %#v", got, wantIDs)
	}
}

// TestQueuePersist_EmptyQueue_NoResidueOnDisk proves an empty queue leaves no
// trace on disk: absent entirely before any mutation, and removed (not
// rewritten as an empty array) once drained back to empty.
func TestQueuePersist_EmptyQueue_NoResidueOnDisk(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	id := sess.ID()
	ctx := context.Background()
	path := queuePersistFilePath(dir, id)

	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("queue file present before any queue mutation: stat err=%v", err)
	}

	if err := sess.Enqueue(ctx, "alpha"); err != nil {
		t.Fatalf("Enqueue alpha: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("legacy queue file created by client enqueue: stat err=%v", err)
	}

	popped := sess.popQueueHead()
	if popped.Text != "alpha" {
		t.Fatalf("popped = %q, want alpha", popped.Text)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("queue file still present after draining back to empty (want removed, not an empty-array residue): stat err=%v", err)
	}
	sess.Close()

	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()
	if depth := restored.queueDepth(); depth != 1 {
		t.Fatalf("restored QueueDepth = %d, want 1 (claimed input returns runnable)", depth)
	}
}

func TestQueuePersist_CrashBetweenClaimAndConsume_ReturnsRunnable(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	id := sess.ID()
	enqueueTexts(t, sess, "alpha", "bravo")

	// popQueueHead is the exact primitive the drain loop (session_lifecycle.go)
	// uses to dequeue the next queued message before feeding it to
	// processOneInput. Deliberately NOT calling Close() afterward and NOT
	// running any turn: this simulates the daemon dying in the gap between
	// "dequeued, persisted" and "durably recorded as a transcript turn."
	popped := sess.popQueueHead()
	if popped.Text != "alpha" {
		t.Fatalf("popped = %q, want alpha", popped.Text)
	}
	claimedRevision := sess.clientMutations.Snapshot().QueueRevision

	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()

	gotTexts := restored.QueueTexts()
	if !reflect.DeepEqual(gotTexts, []string{"alpha", "bravo"}) {
		t.Fatalf("restored QueueTexts = %#v, want [alpha bravo]", gotTexts)
	}
	if got := restored.clientMutations.Snapshot().QueueRevision; got != claimedRevision+1 {
		t.Fatalf("recovery queue revision = %d, want %d", got, claimedRevision+1)
	}
}

// TestQueuePersist_DrainSteering_CrashLosesAtMostInFlightItem pins the
// at-most-one crash-window bound for the steering queue (kata 5em1, closing
// design review Important-1's wider window). injectDrainedSteering consumes the
// steering batch pop-one/persist/consume per message (peekSteeringForTurn to
// fold provenance upfront, then popSteeringHead + consumeSteeringMessage per
// item), so the persisted queue shrinks as each message is durably recorded —
// exactly like popQueueHead for the input queue. A crash between a message's
// pop (persist-shrunk) and its durable consume loses only that single
// in-flight message; every message not yet popped stays durably queued (never
// duplicated, never resurrected past the persisted state), and every message
// already consumed survives in the transcript.
func TestQueuePersist_DrainSteering_CrashLosesAtMostInFlightItem(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	id := sess.ID()

	sess.SteerFromUser("alpha")
	sess.SteerFromUser("bravo")
	sess.SteerFromUser("charlie")

	// Drive the exact primitives injectDrainedSteering's loop runs — not a
	// hand-rolled imitation. peekSteeringForTurn folds the whole batch's
	// provenance upfront without removing anything; then each iteration pops the
	// head (persisting the shrunk queue) and durably records it.
	peeked, _ := sess.peekSteeringForTurn()
	if len(peeked) != 3 {
		t.Fatalf("peeked = %d entries, want 3", len(peeked))
	}

	// Iteration 1 completes: pop alpha (persists queue as [bravo charlie]) and
	// durably consume it.
	first, ok := sess.popSteeringHead()
	if !ok || first.Text != "alpha" {
		t.Fatalf("first pop = %q ok=%v, want alpha", first.Text, ok)
	}
	sess.consumeSteeringMessage(first)

	// Iteration 2 crashes mid-window: pop bravo (persists queue as [charlie]),
	// then the daemon dies BEFORE consumeSteeringMessage durably records it.
	// Deliberately NOT consuming bravo and NOT calling Close().
	second, ok := sess.popSteeringHead()
	if !ok || second.Text != "bravo" {
		t.Fatalf("second pop = %q ok=%v, want bravo", second.Text, ok)
	}

	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()

	// Claimed but unincorporated bravo returns to runnable state; charlie was
	// never claimed and remains behind it.
	got := restored.SteeringQueueSnapshot()
	if len(got) != 2 || got[0].Text != "bravo" || got[1].Text != "charlie" {
		t.Fatalf("restored SteeringQueueSnapshot = %#v, want [bravo charlie]", got)
	}
	// alpha survived because consumeSteeringMessage durably appended it to the
	// transcript/history before the crash; bravo did not and remains runnable.
	foundAlpha := false
	for _, turn := range restored.history {
		if turn.Kind == schema.TurnSteering && turn.Message.Text() == "alpha" {
			foundAlpha = true
		}
		if turn.Kind == schema.TurnSteering && turn.Message.Text() == "bravo" {
			t.Fatalf("restored history unexpectedly contains unincorporated bravo; kinds=%v", restored.history)
		}
	}
	if !foundAlpha {
		t.Fatalf("restored history missing alpha's steering turn (should have been durably recorded before the crash); kinds=%v", restored.history)
	}
}

func TestSaveQueues_DoesNotFollowSymlinkPlantedAtTempName(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	path := queuesFilePath(stateDir, "sid1")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(stateDir, "victim")
	if err := os.WriteFile(victim, []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, path+".tmp"); err != nil {
		t.Fatal(err)
	}
	if err := saveQueues(stateDir, "sid1", []steeringMessage{{Text: "steer"}}); err != nil {
		t.Fatalf("saveQueues: %v", err)
	}
	if got, _ := os.ReadFile(victim); string(got) != "untouched" {
		t.Fatalf("save followed the planted symlink: victim = %q", got)
	}
	steering, err := loadQueues(stateDir, "sid1")
	if err != nil || len(steering) != 1 || steering[0].Text != "steer" {
		t.Fatalf("loadQueues = %v, %v; want the saved steering message", steering, err)
	}
}

// Queued steering is the user's pending input, so the snapshot is private to
// them whatever the umask.
func TestSaveQueues_SnapshotIsPrivate(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("file modes are not POSIX permission bits on windows")
	}
	stateDir := t.TempDir()
	if err := saveQueues(stateDir, "sid1", []steeringMessage{{Text: "steer"}}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(queuesFilePath(stateDir, "sid1"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("snapshot mode = %v, want 0600", info.Mode().Perm())
	}
}

func TestSaveQueues_RoundTripAndEmptyRemoval(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	steering := []steeringMessage{{Text: "steer"}}
	if err := saveQueues(stateDir, "sid1", steering); err != nil {
		t.Fatalf("saveQueues: %v", err)
	}
	gotSteering, err := loadQueues(stateDir, "sid1")
	if err != nil {
		t.Fatalf("loadQueues: %v", err)
	}
	if len(gotSteering) != 1 || gotSteering[0].Text != "steer" {
		t.Fatalf("round trip = %v", gotSteering)
	}
	if err := saveQueues(stateDir, "sid1", nil); err != nil {
		t.Fatalf("saveQueues empty: %v", err)
	}
	if _, err := os.Stat(queuesFilePath(stateDir, "sid1")); !os.IsNotExist(err) {
		t.Fatalf("empty snapshot left the file behind: stat err=%v", err)
	}
	if err := saveQueues(stateDir, "sid1", nil); err != nil {
		t.Fatalf("saveQueues empty with no file: %v", err)
	}
}

func TestQueuesPersistence_BlankStateDirAndMissingFileAreNoOps(t *testing.T) {
	t.Parallel()
	if err := saveQueues("", "sid1", []steeringMessage{{Text: "hi"}}); err != nil {
		t.Fatalf("saveQueues with blank stateDir: %v", err)
	}
	for _, dir := range []string{"", t.TempDir()} {
		steering, err := loadQueues(dir, "sid1")
		if err != nil || steering != nil {
			t.Fatalf("loadQueues(%q) = %v, %v; want nothing", dir, steering, err)
		}
	}
}

func TestLoadQueues_CorruptSnapshotIsAnError(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	path := queuesFilePath(stateDir, "sid1")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadQueues(stateDir, "sid1"); err == nil {
		t.Fatal("expected a decode error")
	}
}

func TestLoadQueues_IgnoresLegacyInputKey(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	path := queuesFilePath(stateDir, "sid1")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"steering":[{"text":"steer"}],"input":[{"text":"legacy"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	steering, err := loadQueues(stateDir, "sid1")
	if err != nil {
		t.Fatalf("loadQueues: %v", err)
	}
	if len(steering) != 1 || steering[0].Text != "steer" {
		t.Fatalf("loadQueues = %#v, want single steering entry", steering)
	}
}

// TestCovDeliverHookUserMessage_Empty covers the empty-text guard in
// deliverHookUserMessage.
func TestCovDeliverHookUserMessage_Empty(t *testing.T) {
	t.Parallel()
	s := &Session{id: "session_1", stream: newEventStream(4)}
	s.deliverHookUserMessage("")
	s.deliverHookUserMessage("  ")
	if got := len(s.Events()); got != 0 {
		t.Fatalf("empty hook user messages emitted %d warnings, want 0", got)
	}

	// Prove the sink is live so the zero count above observes the guard rather
	// than an inert fixture.
	s.deliverHookUserMessage("visible hook warning")
	if got := len(s.Events()); got != 1 {
		t.Fatalf("non-empty hook user message emitted %d warnings, want 1", got)
	}
	event := <-s.Events()
	warning, ok := event.Data.(events.WarningData)
	if !ok || event.Kind != events.EventWarning || event.SessionID != "session_1" || warning.Source != "hook" || warning.Message != "visible hook warning" {
		t.Fatalf("hook warning event = %#v with data %#v", event, event.Data)
	}
}

func TestRestartCancellationRoutesThroughParentSystemNotificationQueue(t *testing.T) {
	t.Parallel()
	parent := newTestSession(t)
	parent.stateDir = t.TempDir()
	child := newTestSession(t)
	child.cfg.spawn.parentSessionID = parent.ID()
	child.cfg.spawn.parentSystemNotification = parent.routeSystemNotification
	parent.subagents.track(&subagent{id: child.ID(), sess: child})

	const payload = "route-system-notification-payload"
	if !child.routeSystemNotification(parent.ID(), payload) {
		t.Fatal("child-to-parent system notification route was rejected")
	}

	parent.mu.Lock()
	if len(parent.inbox.SteeringSnapshot()) != 1 {
		parent.mu.Unlock()
		t.Fatalf("parent steering queue = %+v, want one system notification", parent.inbox.SteeringSnapshot())
	}
	message := parent.inbox.SteeringSnapshot()[0]
	parent.mu.Unlock()
	if message.Text != payload {
		t.Errorf("system notification text = %q, want %q", message.Text, payload)
	}
	if message.Kind != events.SteeringKindNotification {
		t.Errorf("system notification kind = %q, want %q", message.Kind, events.SteeringKindNotification)
	}
	steering, err := loadQueues(parent.stateDir, parent.ID())
	if err != nil {
		t.Fatalf("load persisted system notification: %v", err)
	}
	if len(steering) != 1 || steering[0].Text != payload || steering[0].Kind != events.SteeringKindNotification {
		t.Fatalf("persisted steering queue = %+v, want one system notification carrying payload", steering)
	}
}

// TestCovRouteSystemNotification covers routeSystemNotification.
func TestCovRouteSystemNotification(t *testing.T) {
	t.Parallel()
	// nil session — false.
	var s *Session
	if s.routeSystemNotification("sess_1", "msg") {
		t.Fatal("nil session should return false")
	}

	// Empty receiverSessionID — false.
	s2 := &Session{}
	if s2.routeSystemNotification("", "msg") {
		t.Fatal("empty receiver should return false")
	}

	// Whitespace receiverSessionID — false.
	if s2.routeSystemNotification("  ", "msg") {
		t.Fatal("whitespace receiver should return false")
	}

	// Same session ID — should enqueue system notification.
	// This requires a full session setup; the nil-fields path would panic
	// on enqueueSystemNotification -> trySteerWithProvenanceAndNotify.
	// Test the descendant lookup path with no descendants — false (no parent router).
	s3 := &Session{id: "sess_3"}
	if s3.routeSystemNotification("other_session", "msg") {
		t.Fatal("non-matching session with no descendants/parent should return false")
	}

	// With parent system notification router.
	called := false
	s4 := &Session{id: "sess_4"}
	s4.cfg.spawn.parentSystemNotification = func(receiver, msg string) bool {
		if receiver != "ancestor_session" || msg != "msg" {
			t.Fatalf("parent router arguments = (%q, %q)", receiver, msg)
		}
		called = true
		return true
	}
	if !s4.routeSystemNotification("ancestor_session", "msg") {
		t.Fatal("parent router should return true")
	}
	if !called {
		t.Fatal("parent router should be called")
	}
}

// TestCovNextTurnContext covers queuedInputDrainConfig.nextTurnContext.
func TestCovNextTurnContext2(t *testing.T) {
	t.Parallel()
	rootCtx := context.Background()

	// No nextCtx factory — returns rootCtx.
	cfg := queuedInputDrainConfig{rootCtx: rootCtx}
	if cfg.nextTurnContext() != rootCtx {
		t.Fatal("nil nextCtx should return rootCtx")
	}

	// nextCtx returns nil — returns rootCtx.
	cfg.nextCtx = func(ctx context.Context) (context.Context, context.CancelFunc) {
		return nil, nil
	}
	if cfg.nextTurnContext() != rootCtx {
		t.Fatal("nil next should return rootCtx")
	}

	// nextCtx returns non-nil — returns that context.
	childCtx, childCancel := context.WithCancel(rootCtx)
	cfg.nextCtx = func(ctx context.Context) (context.Context, context.CancelFunc) {
		if ctx != rootCtx {
			t.Fatal("nextCtx should receive rootCtx")
		}
		return childCtx, childCancel
	}
	if cfg.nextTurnContext() != childCtx {
		t.Fatal("non-nil next should return child context")
	}
	childCancel()
}

// TestCovWithQueuedInputDrainOnInterruptHandler covers
// WithQueuedInputDrainOnInterruptHandler.
func TestCovWithQueuedInputDrainOnInterruptHandler(t *testing.T) {
	t.Parallel()
	rootCtx := context.Background()
	nextCalled := false
	nextCtx := func(ctx context.Context) (context.Context, context.CancelFunc) {
		nextCalled = true
		return context.WithCancel(ctx)
	}
	ctx := WithQueuedInputDrainOnInterruptHandler(context.Background(), rootCtx, nextCtx)
	cfg, ok := ctx.Value(queuedInputDrainContextKey{}).(queuedInputDrainConfig)
	if !ok {
		t.Fatal("should set drain config")
	}
	if cfg.nextCtx == nil {
		t.Fatal("nextCtx should be set")
	}

	// Trigger nextCtx to verify it's wired.
	got := cfg.nextTurnContext()
	if !nextCalled {
		t.Fatal("nextCtx should have been called")
	}
	if got == nil {
		t.Fatal("should return non-nil context")
	}
}

// TestCovAppendSteeringTurn covers appendSteeringTurn.
func TestCovAppendSteeringTurn(t *testing.T) {
	t.Parallel()
	s := &Session{id: "session_1", stream: newEventStream(2)}
	s.appendSteeringTurn("steer now", events.SteeringKindHookContext)
	if len(s.history) != 1 || s.history[0].Kind != schema.TurnSteering || s.history[0].SteeringKind != events.SteeringKindHookContext || s.history[0].Message.Text() != "steer now" {
		t.Fatalf("steering history = %+v", s.history)
	}
	// The turns recorded before the transcript attaches are the ones Attach
	// releases.
	held := s.recorder.Attach()
	if len(held) != 1 || held[0].SteeringKind != events.SteeringKindHookContext || held[0].Message.Text() != "steer now" {
		t.Fatalf("persisted steering queue = %+v", held)
	}
	event := <-s.Events()
	data, ok := event.Data.(events.SteeringInjectedData)
	if !ok || event.Kind != events.EventSteeringInjected || event.SessionID != "session_1" || data.Text != "steer now" || data.Kind != events.SteeringKindHookContext {
		t.Fatalf("steering event = %#v with data %#v", event, event.Data)
	}
}

// TestCovAppendSteeringTurnDurablyForOwner covers appendSteeringTurnDurablyForOwner: durable persistence, the owning turn, and failure ordering.
func TestCovAppendSteeringTurnDurablyForOwner(t *testing.T) {
	t.Run("persists before history", func(t *testing.T) {
		path := t.TempDir() + "/session.transcript.jsonl"
		writer, err := transcript.NewWriter(path, transcript.Header{SessionID: "session_1"})
		if err != nil {
			t.Fatalf("NewWriter: %v", err)
		}
		t.Cleanup(func() { _ = writer.Close() })
		s := &Session{id: "session_1", transcript: writer, stream: newEventStream(1)}
		s.recorder.Attach()
		if err := s.appendSteeringTurnDurablyForOwner("durable steer", events.SteeringKindNotification, "turn_owner"); err != nil {
			t.Fatalf("appendSteeringTurnDurablyForOwner: %v", err)
		}
		if len(s.history) != 1 || s.history[0].Kind != schema.TurnSteering || s.history[0].SteeringKind != events.SteeringKindNotification || s.history[0].OwningTurnID != "turn_owner" || s.history[0].Message.Text() != "durable steer" {
			t.Fatalf("durable steering history = %+v", s.history)
		}
		loaded, err := transcriptview.ReadTranscriptFull(context.Background(), path, "")
		if err != nil {
			t.Fatalf("read persisted transcript: %v", err)
		}
		if len(loaded.Entries) != 1 {
			t.Fatalf("persisted entries = %d, want 1", len(loaded.Entries))
		}
		turn := loaded.Entries[0].Turn
		if turn.Kind != schema.TurnSteering || turn.SteeringKind != events.SteeringKindNotification || turn.OwningTurnID != "turn_owner" || turn.Message.Role != llm.RoleUser || turn.Message.Text() != "durable steer" {
			t.Fatalf("persisted durable turn = %+v", turn)
		}
	})

	t.Run("sync failure warns and skips history", func(t *testing.T) {
		path := t.TempDir() + "/failed.transcript.jsonl"
		fs := newAttentionFailNextSyncFS()
		writer, err := transcript.NewWriterWithFS(fs, path, transcript.Header{SessionID: "session_fail"})
		if err != nil {
			t.Fatalf("NewWriterWithFS: %v", err)
		}
		t.Cleanup(func() { _ = writer.Close() })
		fs.failNextSync()
		s := &Session{id: "session_fail", transcript: writer, stream: newEventStream(1)}
		s.recorder.Attach()
		err = s.appendSteeringTurnDurablyForOwner("must not enter history", events.SteeringKindNotification, "turn_owner")
		if err == nil || !strings.Contains(err.Error(), "injected attention resolution sync failure") {
			t.Fatalf("durable append error = %v", err)
		}
		if len(s.history) != 0 {
			t.Fatalf("failed durable append changed history: %+v", s.history)
		}
		event := <-s.Events()
		warning, ok := event.Data.(events.WarningData)
		wantWarning := events.WarningData{
			Message: "transcript write failed: sync transcript entry: injected attention resolution sync failure",
			Source:  "evener",
			Title:   "Evener error",
			Hint:    "Check the Evener session log and daemon state.",
		}
		if !ok || event.Kind != events.EventWarning || event.SessionID != "session_fail" || !reflect.DeepEqual(warning, wantWarning) {
			t.Fatalf("durable failure warning = %#v with data %#v", event, event.Data)
		}
	})
}

// A message the user queued has to run even when the agent is holding an
// unanswered question.
//
// The entry gate refuses every non-user kind while a question is pending, so
// that a delegate or a job finishing cannot silently resolve a question the
// user is still reading. Queued input is not that: it is the user speaking, and
// a user who types instead of answering has moved past the question. The drain
// loop already runs queued input ahead of everything else while awaiting,
// so the only thing in the way is the kind the wake arrives as.

func TestQueuedInputRunsWhileAQuestionIsPending(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	serveSessionWithMutationStore(t, s)
	queueOneMutation(t, s, "cm-queued-under-ask", "never mind that, do this instead")

	s.mu.Lock()
	s.questions.Replace([]admission.AskQuestion{{Header: "pick", Question: "which one?"}})
	s.syncIdleBlockedLocked()
	s.mu.Unlock()

	if _, _, err := s.ProcessPendingUserInput(context.Background(), nil); err != nil {
		t.Fatalf("ProcessPendingUserInput: %v", err)
	}

	if depth := s.queueDepth(); depth != 0 {
		t.Fatalf("queue depth = %d, want the message consumed; a message accepted and never run is lost more quietly than a refusal", depth)
	}
	// Jesse's ruling: the user's message supersedes the question. Leaving the
	// ask pending would show a question the daemon has already moved past.
	s.mu.Lock()
	pending := len(s.questions.Questions())
	s.mu.Unlock()
	if pending != 0 {
		t.Fatalf("askPending = %d after the queued message ran, want it cleared", pending)
	}
}

// TestProcessPendingUserInputIsANoOpWithAnEmptyQueue keeps the wake cheap and safe:
// it fires unconditionally on acceptance and on replay, so it lands on an empty
// queue routinely and must not manufacture a turn out of nothing.
func TestProcessPendingUserInputIsANoOpWithAnEmptyQueue(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	serveSessionWithMutationStore(t, s)

	_, ran, err := s.ProcessPendingUserInput(context.Background(), nil)
	if err != nil {
		t.Fatalf("ProcessPendingUserInput on an empty queue: %v", err)
	}
	if ran {
		t.Fatal("ProcessPendingUserInput reported a turn on an empty queue")
	}
}

// TestProcessPendingUserInputReportsTheTurnItClaims gives the daemon the turn id at
// the moment the claim becomes real, which is what lets it publish the running
// turn and wire cancellation to it -- the same contract
// ProcessClientMutationStart has.
func TestProcessPendingUserInputReportsTheTurnItClaims(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	serveSessionWithMutationStore(t, s)
	queueOneMutation(t, s, "cm-queued-reported", "run me")

	var reported string
	if _, ran, err := s.ProcessPendingUserInput(context.Background(), func(turnID string) {
		reported = turnID
	}); err != nil || !ran {
		t.Fatalf("ProcessPendingUserInput: ran=%v err=%v", ran, err)
	}
	if reported == "" {
		t.Fatal("ProcessPendingUserInput ran a turn without reporting its id; the daemon cannot publish or cancel it")
	}
	if got := s.clientMutations.Snapshot().Journal["cm-queued-reported"].StableTurnID; got != reported {
		t.Fatalf("reported turn %q, but the mutation's durable turn is %q", reported, got)
	}
}

func TestQueuedInputWakeReachesTheDaemon(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	serveSessionWithMutationStore(t, s)

	wakes := 0
	s.SetPendingUserInputWakeFunc(func() { wakes++ })

	if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "cm-queued-wake",
		Input:            []appwire.InputItem{{Type: "text", Text: "run me"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	if wakes == 0 {
		t.Fatal("accepting a queued message did not wake the daemon's queued-input path")
	}
}

// TestSteeringIsDeliveredWhileAQuestionIsPending is the other half of the same
// defect. Steering has no turn of its own to run -- it is drained into whatever
// turn is starting -- so an empty user turn is what carries it, and that turn
// has to get past the same gate a queued message does.
func TestSteeringIsDeliveredWhileAQuestionIsPending(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	serveSessionWithMutationStore(t, s)
	if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "cm-steer-under-ask",
		Input:            []appwire.InputItem{{Type: "text", Text: "take this into account"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}

	s.mu.Lock()
	s.questions.Replace([]admission.AskQuestion{{Header: "pick", Question: "which one?"}})
	s.syncIdleBlockedLocked()
	s.mu.Unlock()

	if _, ran, err := s.ProcessPendingUserInput(context.Background(), nil); err != nil || !ran {
		t.Fatalf("ProcessPendingUserInput with steering pending: ran=%v err=%v", ran, err)
	}
	if s.hasPendingSteering() {
		t.Fatal("the steer is still pending; it was accepted and never delivered, which is quieter than the refusal it replaced")
	}
}

// TestSteeringWakeReachesTheDaemon pins the routing: steering's wake has to go
// to the user-input path, not the notification one the entry gate refuses.
func TestSteeringWakeReachesTheDaemon(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	serveSessionWithMutationStore(t, s)

	wakes := 0
	s.SetPendingUserInputWakeFunc(func() { wakes++ })

	if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "cm-steer-wake",
		Input:            []appwire.InputItem{{Type: "text", Text: "steer me"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	if wakes == 0 {
		t.Fatal("accepting a steer did not wake the daemon's pending-user-input path")
	}
}

// pendingInputJournalFixture records nAccepted settled client mutations in the
// store's journal, the way a long session accumulates them: the journal is
// never pruned, so every accepted mutation for the life of the session stays in
// it.
func pendingInputJournalFixture(t *testing.T, s *Session, nAccepted int) {
	t.Helper()
	if err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		for i := range nAccepted {
			id := fmt.Sprintf("cm-bulk-%05d", i)
			payload := []byte(`{"input":[{"type":"text","text":"older message"}]}`)
			sum := sha256.Sum256(payload)
			snapshot.Journal[id] = mutationstore.Record{
				ClientMutationID: id,
				Method:           mutationstore.MethodQueue,
				Actor:            schema.SessionActor{Kind: "human"},
				// Settled history: this is what makes the journal grow.
				OperationState:    mutationstore.OperationTerminal,
				ExecutionState:    "incorporated",
				ProjectionState:   "reflected",
				Payload:           payload,
				PayloadHash:       hex.EncodeToString(sum[:]),
				Result:            []byte(`{"receipt":{"disposition":"applied"}}`),
				AttemptGeneration: 1,
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("bulk journal fixture: %v", err)
	}
}

// TestHasPendingUserInputToRunDoesNotCloneTheJournal keeps the yes/no question
// cheap as a session ages.
//
// Every accepted client mutation stays in the journal for the life of the
// session, and the predicate runs once per serve-loop iteration since #6462.
// Answering it by taking a snapshot deep-copies that whole growing journal,
// which is the one thing this predicate must not do: it reads a few scalars and
// the head of two lists.
//
// The ceiling is bytes, not allocation count, because the failure is a large
// copy rather than many small ones. A 20,000-record fixture whose payloads and
// results are ~40 bytes each is several megabytes if it is cloned and a few
// hundred bytes if it is not, so the ceiling sits far from both. This test must
// stay serial (no t.Parallel): runtime.MemStats describes the whole process, and
// a concurrent test in this package would perturb the measurement.
func TestHasPendingUserInputToRunDoesNotCloneTheJournal(t *testing.T) {
	s := newTestSessionForEnvctx(t)
	serveSessionWithMutationStore(t, s)
	pendingInputJournalFixture(t, s, 20_000)

	// The fixture holds no runnable work: an empty queue and no steering. The
	// cheap answer must agree with the cloning one it replaces.
	if s.hasPendingUserInputToRun() {
		t.Fatal("a journal of settled history with an empty queue reported work to run")
	}

	_ = s.hasPendingUserInputToRun() // warm the call once
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	const iters = 20
	for range iters {
		_ = s.hasPendingUserInputToRun()
	}
	runtime.ReadMemStats(&after)
	bytesPerOp := float64(after.TotalAlloc-before.TotalAlloc) / float64(iters)
	t.Logf("hasPendingUserInputToRun over 20,000 journal records allocates %.0f bytes per call", bytesPerOp)
	// A clone of this fixture is megabytes; the predicate needs no allocation at
	// all. The ceiling is generous so it pins the clone's absence, not an exact
	// allocation count that ordinary refactoring could move.
	const ceiling = 64 * 1024
	if bytesPerOp > ceiling {
		t.Fatalf("hasPendingUserInputToRun allocates %.0f bytes per call over 20,000 journal records, ceiling %d; the predicate must not clone the journal", bytesPerOp, ceiling)
	}
}

// TestRunnableClientMutationStartTurnIDDoesNotCloneTheJournal is the same guard
// for the serve loop's other probe. It runs beside the queued-input probe on
// every iteration, and against the same committed generation, so cloning there
// pays the journal's whole size a second time for an answer the generation
// already holds.
//
// Serial for the same reason as the test above: runtime.MemStats describes the
// whole process.
func TestRunnableClientMutationStartTurnIDDoesNotCloneTheJournal(t *testing.T) {
	s := newTestSessionForEnvctx(t)
	serveSessionWithMutationStore(t, s)
	pendingInputJournalFixture(t, s, 20_000)

	// The fixture holds no runnable start; the cheap answer must agree.
	if _, runnable := s.runnableClientMutationStartTurnID(); runnable {
		t.Fatal("a journal of settled history with no pending execution reported a runnable start")
	}

	_, _ = s.runnableClientMutationStartTurnID() // warm the call once
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	const iters = 20
	for range iters {
		_, _ = s.runnableClientMutationStartTurnID()
	}
	runtime.ReadMemStats(&after)
	bytesPerOp := float64(after.TotalAlloc-before.TotalAlloc) / float64(iters)
	t.Logf("runnableClientMutationStartTurnID over 20,000 journal records allocates %.0f bytes per call", bytesPerOp)
	const ceiling = 64 * 1024
	if bytesPerOp > ceiling {
		t.Fatalf("runnableClientMutationStartTurnID allocates %.0f bytes per call over 20,000 journal records, ceiling %d; the probe must not clone the journal", bytesPerOp, ceiling)
	}
}

// mustSessionMetaForTest loads a session's stored metadata for a call to
// LoadSessionDelegateStatus, which never reads meta.json itself.
func mustSessionMetaForTest(t *testing.T, stateDir, sessionID string) schema.SessionMeta {
	t.Helper()
	meta, err := schema.LoadSessionMeta(stateDir, sessionID)
	if err != nil {
		t.Fatalf("load meta for %s: %v", sessionID, err)
	}
	return meta
}

func TestDetailedStatusUsesNamespacedSkillCatalogKey(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.skills.SetDiscovery(skill.Catalog{Entries: map[string]skill.Descriptor{
		"plugin:simplify": {CatalogName: "plugin:simplify", Controls: skill.InvocationControls{UserInvocable: true}, Meta: skill.SkillMeta{Name: "simplify", Description: "rewrite", SkillFile: writeSkillBodyFile(t, "body")}},
	}}, nil)
	got := s.DetailedStatus()
	if len(got.Skills) != 1 || got.Skills[0].Name != "plugin:simplify" {
		t.Fatalf("skills = %+v", got.Skills)
	}
	if got.Skills[0].Dir != "" || got.Skills[0].SkillFile != "" {
		t.Fatalf("skills exposed filesystem metadata: %+v", got.Skills[0])
	}
}

func TestSession_DetailedStatus_DelegatesMatchControllerFoldAfterReopen(t *testing.T) {
	fixture := newColdDelegateFixtureConfigured(t, "", func(descriptor *delegatestore.Descriptor) {
		descriptor.Description = "stable status description"
		descriptor.ParentWatchGranted = true
		descriptor.DelegationAllowance = 2
	})
	want, _, err := LoadSessionDelegateStatus(context.Background(), fixture.stateDir, fixture.meta.ID, fixture.meta)
	if err != nil {
		t.Fatalf("cold stable status: %v", err)
	}
	reopened, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	defer reopened.Close()
	gotStatus := reopened.DetailedStatus()
	if len(want) != 1 || len(gotStatus.Delegates) != 1 {
		t.Fatalf("cold/reopened stable delegates = %d/%d, want 1/1", len(want), len(gotStatus.Delegates))
	}
	if !reflect.DeepEqual(want, gotStatus.Delegates) {
		t.Fatalf("stable status differs from reopened fold:\ncold=%+v\nreopened=%+v", want, gotStatus.Delegates)
	}
	got := gotStatus.Delegates[0]
	if got.DelegateID != fixture.delegateID || got.ChildSessionID != fixture.childID || got.OwnerSessionID != fixture.meta.ID || got.Type != "delegate" || got.Phase != "idle" || got.ProjectionRevision == 0 {
		t.Fatalf("stable delegate status = %+v", got)
	}
	if got.Description != "stable status description" || !got.ParentWatchGranted || got.DelegationAllowance != 2 {
		t.Fatalf("descriptor fidelity = %+v", got)
	}
}

func TestDelegateAttention_RestoreAndColdRead(t *testing.T) {
	tests := []struct {
		name              string
		pending           bool
		owed              bool
		journalAttention  bool
		lifecycle         string
		transcriptFailure string
		wantAttention     bool
		wantColdError     bool
		// wantLost says that the read reports the lost transcript of this
		// delegate, and that the restore closes the delegate.
		wantLost bool
	}{
		{name: "stale false with pending attention", pending: true, wantAttention: true},
		{name: "stale true without pending attention", journalAttention: true},
		{name: "closed delegate is ineligible", journalAttention: true, lifecycle: "closed", transcriptFailure: "missing"},
		{name: "stopping delegate is ineligible", journalAttention: true, lifecycle: "stopping", transcriptFailure: "missing"},
		{name: "permanently fenced delegate is ineligible", journalAttention: true, lifecycle: "fenced", transcriptFailure: "missing"},
		{name: "eligible missing transcript costs its delegate alone", journalAttention: true, transcriptFailure: "missing", wantLost: true},
		{name: "eligible unreadable transcript is an error", transcriptFailure: "unreadable", wantColdError: true},
		{name: "owed generation is admitted before boolean repair", owed: true, journalAttention: true},
	}
	const siblingDelegateID, siblingChildID = "dlg_readable_sibling", "readablesibling"

	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fixture := newColdDelegateFixture(t, "")
			targetDelegateID := fixture.delegateID
			targetChildID := fixture.childID
			if tt.lifecycle == "fenced" {
				targetDelegateID = "dlg_permanently_fenced"
				targetChildID = "permanentlyfenced"
			}
			childPath := transcriptPath(fixture.stateDir, targetChildID)
			attentionID := fmt.Sprintf("watch:restore-cold-read:%02d", i)

			if tt.pending || tt.owed {
				if appended, err := delivery.AppendColdNotification(
					childPath, targetChildID, attentionID, "restore and cold-read attention",
					time.Unix(1_700_000_500, 0).UTC(), transcript.OpenWriterForSession,
				); err != nil || !appended {
					t.Fatalf("append attention = appended:%t err:%v", appended, err)
				}
			}
			if tt.owed {
				writer, _, err := transcript.OpenWriterForSession(childPath, targetChildID)
				if err != nil {
					t.Fatalf("open owed attention transcript: %v", err)
				}
				if _, err := writer.Record(delegateAttentionResolutionTurnForGeneration(attentionID, attentionfold.Consumed, 1), transcript.RecordOptions{Door: transcript.DoorDurable}); err != nil {
					_ = writer.Close()
					t.Fatalf("append owed resolution: %v", err)
				}
				if err := writer.Close(); err != nil {
					t.Fatalf("close owed attention transcript: %v", err)
				}
			}

			if tt.journalAttention || tt.lifecycle != "" {
				store, err := delegatestore.Open(delegateResourceStorePath(fixture.stateDir, fixture.meta.ID))
				if err != nil {
					t.Fatalf("open delegate store: %v", err)
				}
				events, err := store.Load()
				if err != nil {
					_ = store.Close()
					t.Fatalf("load delegate store: %v", err)
				}
				state, err := delegatestore.Fold(events)
				if err != nil {
					_ = store.Close()
					t.Fatalf("fold delegate store: %v", err)
				}
				appendEvents := make([]delegatestore.Event, 0, 3)
				if tt.lifecycle == "fenced" {
					descriptor := state[fixture.delegateID].Descriptor
					descriptor.ChildSessionID = targetChildID
					descriptor.TranscriptRef = bucketref.RefFor("", targetChildID)
					descriptor.ParentDelegateID = fixture.delegateID
					appendEvents = append(appendEvents, delegatestore.Event{
						Kind:       delegatestore.EventDelegateCreated,
						DelegateID: targetDelegateID,
						Created:    &delegatestore.DelegateCreated{Descriptor: descriptor},
					})
				}
				if tt.wantLost {
					descriptor := state[fixture.delegateID].Descriptor
					descriptor.ChildSessionID = siblingChildID
					descriptor.TranscriptRef = bucketref.RefFor("", siblingChildID)
					siblingMeta := mustSessionMetaForTest(t, fixture.stateDir, fixture.childID)
					siblingMeta.ID = siblingChildID
					if err := schema.SaveSessionMeta(fixture.stateDir, siblingMeta); err != nil {
						t.Fatalf("save sibling meta: %v", err)
					}
					writer, err := transcript.NewWriter(transcriptPath(fixture.stateDir, siblingChildID), transcript.Header{
						SessionID:       siblingChildID,
						ParentSessionID: fixture.meta.ID,
						Task:            descriptor.Task,
						ProfileID:       descriptor.ResolvedProfileID,
						Model:           descriptor.ResolvedModel,
						WorkingDir:      fixture.workspace,
						Depth:           1,
					})
					if err != nil {
						t.Fatalf("create sibling transcript: %v", err)
					}
					if err := writer.Close(); err != nil {
						t.Fatalf("close sibling transcript: %v", err)
					}
					appendEvents = append(appendEvents, delegatestore.Event{
						Kind:       delegatestore.EventDelegateCreated,
						DelegateID: siblingDelegateID,
						Created:    &delegatestore.DelegateCreated{Descriptor: descriptor},
					})
				}
				if tt.journalAttention {
					appendEvents = append(appendEvents, delegatestore.Event{
						Kind:       delegatestore.EventDelegateAttentionChanged,
						DelegateID: targetDelegateID,
						AttentionChanged: &delegatestore.DelegateAttentionChanged{
							NeedsAttention: true,
						},
					})
				}
				switch tt.lifecycle {
				case "closed":
					appendEvents = append(appendEvents, delegatestore.Event{
						Kind:               delegatestore.EventDelegateResumabilityClosed,
						DelegateID:         fixture.delegateID,
						ResumabilityClosed: &delegatestore.ResumabilityClosed{Reason: "test closed"},
					})
				case "stopping":
					appendEvents = append(appendEvents, delegatestore.Event{
						Kind:                 delegatestore.EventDelegateSubtreeStopRequested,
						DelegateID:           fixture.delegateID,
						SubtreeStopRequested: &delegatestore.SubtreeStopRequested{TargetDelegateID: fixture.delegateID},
					})
				case "fenced":
					appendEvents = append(appendEvents, delegatestore.Event{
						Kind:               delegatestore.EventDelegateResumabilityClosed,
						DelegateID:         fixture.delegateID,
						ResumabilityClosed: &delegatestore.ResumabilityClosed{Reason: "test permanent fence"},
					})
				}
				if _, _, err := store.AppendBatch(state, appendEvents); err != nil {
					_ = store.Close()
					t.Fatalf("append delegate setup: %v", err)
				}
				if err := store.Close(); err != nil {
					t.Fatalf("close delegate store: %v", err)
				}
			}

			switch tt.transcriptFailure {
			case "missing":
				if err := os.Remove(childPath); err != nil && !os.IsNotExist(err) {
					t.Fatalf("remove child transcript: %v", err)
				}
			case "unreadable":
				if err := os.WriteFile(childPath, []byte("not a transcript\n"), 0o644); err != nil {
					t.Fatalf("corrupt child transcript: %v", err)
				}
			}

			journalPath := delegateResourceStorePath(fixture.stateDir, fixture.meta.ID)
			journalBefore, err := os.ReadFile(journalPath)
			if err != nil {
				t.Fatalf("read journal before cold status: %v", err)
			}
			cold, _, coldErr := LoadSessionDelegateStatus(context.Background(), fixture.stateDir, fixture.meta.ID, fixture.meta)
			if tt.wantColdError {
				if coldErr == nil {
					t.Fatal("cold delegate status accepted an eligible unreadable transcript")
				}
				return
			}
			if coldErr != nil {
				t.Fatalf("cold delegate status: %v", coldErr)
			}
			coldIndex := slices.IndexFunc(cold, func(row DelegateStatusInfo) bool { return row.DelegateID == targetDelegateID })
			if coldIndex < 0 || cold[coldIndex].NeedsAttention != tt.wantAttention {
				t.Fatalf("cold delegate status = %+v, want needs_attention=%t", cold, tt.wantAttention)
			}
			if tt.wantLost && !slices.ContainsFunc(cold, func(row DelegateStatusInfo) bool { return row.DelegateID == siblingDelegateID }) {
				t.Fatalf("cold delegate status = %+v, want the readable sibling listed", cold)
			}
			for _, row := range cold {
				if lost := tt.wantLost && row.DelegateID == targetDelegateID; lost != (len(row.Diagnostics) > 0) {
					t.Fatalf("diagnostics of %s = %q, want some for the lost transcript alone", row.DelegateID, row.Diagnostics)
				}
			}
			if journalAfter, err := os.ReadFile(journalPath); err != nil || !bytes.Equal(journalAfter, journalBefore) {
				t.Fatalf("cold status changed the delegate journal (err=%v)", err)
			}
			journalEvents, err := delegatestore.ReadEvents(journalPath)
			if err != nil {
				t.Fatalf("read journal after cold status: %v", err)
			}
			journalState, err := delegatestore.Fold(journalEvents)
			if err != nil {
				t.Fatalf("fold journal after cold status: %v", err)
			}
			wantJournalAttention := tt.journalAttention && tt.lifecycle == ""
			if got := journalState[targetDelegateID].NeedsAttention; got != wantJournalAttention {
				t.Fatalf("cold status wrote journal needs_attention=%t, want unchanged %t", got, wantJournalAttention)
			}

			var release chan struct{}
			var launchObserved chan error
			if tt.owed {
				release = make(chan struct{})
				launchObserved = make(chan error, 1)
				fixture.adapter.setSteps([]func(llm.Request) llm.Response{func(llm.Request) llm.Response {
					events, err := delegatestore.ReadEvents(delegateResourceStorePath(fixture.stateDir, fixture.meta.ID))
					if err == nil {
						runIndex := -1
						for i, event := range events {
							if event.Kind == delegatestore.EventDelegateRunStarted && event.RunStarted != nil && event.RunStarted.Generation == 1 {
								runIndex = i
							}
						}
						if runIndex < 0 {
							err = errors.New("owed launch journal holds no generation 1 start")
						} else if atLaunch, foldErr := delegatestore.Fold(events[:runIndex+1]); foldErr != nil {
							err = fmt.Errorf("fold the journal at the owed launch: %w", foldErr)
						} else if aggregate := atLaunch[targetDelegateID]; aggregate == nil || aggregate.NeedsAttention || len(aggregate.PendingAttention) != 0 {
							err = fmt.Errorf("owed launch observed before attention repair: projection at the generation 1 start = %+v", aggregate)
						}
					}
					launchObserved <- err
					<-release
					return agenttest.CommunicateResponse(true, "owed attention restored")
				}})
			}
			restored, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
			if err != nil {
				if release != nil {
					close(release)
				}
				t.Fatalf("restore delegate status: %v", err)
			}
			defer func() {
				if release != nil {
					close(release)
				}
				restored.Close()
			}()
			if tt.owed {
				if err := <-launchObserved; err != nil {
					t.Fatalf("owed launch observed before attention repair: %v", err)
				}
			}

			restored.delegateController.mu.Lock()
			aggregate := restored.delegateController.durable[targetDelegateID]
			sibling := restored.delegateController.durable[siblingDelegateID]
			wakeIDs := attentionWakeIDsOf(restored.delegateController, targetDelegateID)
			_, wakePublished := wakeIDs[attentionID]
			wakeCount := len(wakeIDs)
			restored.delegateController.mu.Unlock()
			// A recovered owed generation keeps its queued trigger unheld until
			// the run presents it, so the restored journal still owes attention.
			wantRestoredAttention := tt.wantAttention || tt.owed
			if aggregate == nil || aggregate.NeedsAttention != wantRestoredAttention {
				t.Fatalf("restored aggregate = %+v, want needs_attention=%t", aggregate, wantRestoredAttention)
			}
			if tt.wantLost && (aggregate.Resumable || aggregate.Phase != delegatestore.PhaseClosed || sibling == nil || !sibling.Resumable) {
				t.Fatalf("restored delegates = lost:%+v sibling:%+v, want only the one with the lost transcript closed", aggregate, sibling)
			}
			wantWake := wantRestoredAttention
			wantWakeCount := 0
			if wantWake {
				wantWakeCount = 1
			}
			if wakePublished != wantWake || wakeCount != wantWakeCount {
				t.Fatalf("restored unresolved attention = %#v, want attention=%t count=%d", wakeIDs, wantWake, wantWakeCount)
			}
			if tt.owed && aggregate.Generation != 1 {
				t.Fatalf("owed generation = %d, want 1", aggregate.Generation)
			}
		})
	}
}

func TestSession_DetailedStatus_CoreTools(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	c := llm.NewClient()
	f := newFakeAdapter("openai")
	c.Register(f)

	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("gpt-5")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	ds := sess.DetailedStatus()

	// Should have core tools.
	if len(ds.Tools) == 0 {
		t.Fatal("expected at least one tool")
	}

	// Every registered tool from a vanilla session is "core"; provider-native
	// web search is an extra capability carried by the provider.
	for _, tool := range ds.Tools {
		if tool.Name == "web_search" && tool.Source == "provider" {
			continue
		}
		if tool.Source != "core" {
			t.Errorf("tool %q has source %q, want core", tool.Name, tool.Source)
		}
	}

	// Verify some known core tools are present.
	toolNames := map[string]bool{}
	for _, tool := range ds.Tools {
		toolNames[tool.Name] = true
	}
	for _, name := range []string{"shell", "read_file", "write_file"} {
		if !toolNames[name] {
			t.Errorf("missing core tool %q", name)
		}
	}
	if !toolNames["apply_patch"] && !toolNames["edit_file"] {
		t.Error("missing core file editor tool")
	}
}

func TestSession_DetailedStatus_CustomTool(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	c := llm.NewClient()
	f := newFakeAdapter("openai")
	c.Register(f)

	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("gpt-5")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	// Register a custom tool after session init.
	sess.registerTool("my_custom_tool", "A custom tool", map[string]any{
		"type": "object", "properties": map[string]any{},
	}, func(ctx context.Context, args any) (any, error) {
		return "ok", nil
	})

	ds := sess.DetailedStatus()

	found := false
	for _, tool := range ds.Tools {
		if tool.Name == "my_custom_tool" {
			if tool.Source != "custom" {
				t.Errorf("custom tool source = %q, want custom", tool.Source)
			}
			found = true
		}
	}
	if !found {
		t.Error("custom tool not found in DetailedStatus")
	}
}

func TestSession_DetailedStatus_Skills(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// Create a skill directory.
	skillDir := filepath.Join(dir, "skills", "my-skill")
	os.MkdirAll(skillDir, 0o755)
	os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(`---
name: my-skill
description: A test skill
---
# My Skill
`), 0o644)

	c := llm.NewClient()
	f := newFakeAdapter("openai")
	c.Register(f)

	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("gpt-5")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	ds := sess.DetailedStatus()

	found := false
	for _, skill := range ds.Skills {
		if skill.Name == "my-skill" {
			found = true
			if skill.Description != "A test skill" {
				t.Errorf("skill description = %q, want %q", skill.Description, "A test skill")
			}
		}
	}
	if !found {
		t.Error("skill my-skill not found in DetailedStatus")
	}
}

// The user-advertised completion view (DetailedStatus.Skills) is what a live
// session offers to select. It must not offer the bundled gardening-memory
// skill to a session that cannot save memory, while inspection still retains
// every winner in SkillCatalog.
func TestSession_DetailedStatus_CompletionOmitsUnfollowableSkill(t *testing.T) {
	t.Parallel()
	hasDescriptor := func(list []skill.Descriptor) bool {
		for _, descriptor := range list {
			if descriptor.CatalogName == gardeningMemorySkillName {
				return true
			}
		}
		return false
	}
	hasMeta := func(list []skill.SkillMeta) bool {
		for _, meta := range list {
			if meta.Name == gardeningMemorySkillName {
				return true
			}
		}
		return false
	}
	for _, tc := range []struct {
		name    string
		cfg     SessionConfig
		revoke  string
		offered bool
	}{
		{"enabled", SessionConfig{MemoryStateRoot: t.TempDir(), MemoryProjectID: "fixture-project"}, "", true},
		{"write-revoked", SessionConfig{MemoryStateRoot: t.TempDir(), MemoryProjectID: "fixture-project"}, "memory_write", false},
		{"memory-disabled", SessionConfig{MemoryStateRoot: t.TempDir(), MemoryProjectID: "fixture-project", DisableMemory: true}, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newSession(t, withConfig(tc.cfg))
			if tc.revoke != "" {
				s.reg.Remove(tc.revoke)
			}
			ds := s.DetailedStatus()
			if !hasDescriptor(ds.SkillCatalog) {
				t.Fatalf("inspection dropped %s: %+v", gardeningMemorySkillName, ds.SkillCatalog)
			}
			if got := hasMeta(ds.Skills); got != tc.offered {
				t.Errorf("completion offers %s = %t, want %t: %+v", gardeningMemorySkillName, got, tc.offered, ds.Skills)
			}
		})
	}
}

func TestSession_DetailedStatus_EmptySections(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	c := llm.NewClient()
	f := newFakeAdapter("openai")
	c.Register(f)

	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("gpt-5")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	ds := sess.DetailedStatus()

	// No MCP servers in vanilla session.
	if len(ds.MCP) != 0 {
		t.Errorf("expected no MCP servers, got %d", len(ds.MCP))
	}
	// No plugins in a vanilla session.
	if ds.Plugins == nil {
		t.Fatal("expected an explicit empty plugin slice")
	}
	if len(ds.Plugins) != 0 {
		t.Errorf("expected no plugins, got %d", len(ds.Plugins))
	}
	// No jobs.
	if len(ds.Jobs) != 0 {
		t.Errorf("expected no jobs, got %d", len(ds.Jobs))
	}
	// Core agents are always present.
	foundDefault := false
	foundExplorer := false
	foundSubagent := false
	for _, name := range ds.Agents {
		if name == "default" {
			foundDefault = true
		}
		if name == "explorer" {
			foundExplorer = true
		}
		if name == "subagent" {
			foundSubagent = true
		}
	}
	if !foundDefault {
		t.Errorf("expected core 'default' agent in %v", ds.Agents)
	}
	if !foundExplorer {
		t.Errorf("expected core 'explorer' agent in %v", ds.Agents)
	}
	if !foundSubagent {
		t.Errorf("expected core 'subagent' agent in %v", ds.Agents)
	}
}

func TestSession_DetailedStatus_ConfiguredWorkflowPlugin(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	c := llm.NewClient()
	f := newFakeAdapter("openai")
	c.Register(f)

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5"), execenv.NewLocalExecutionEnvironment(dir), coordinatorWorkflowSessionConfig(t, SessionConfig{}))
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	ds := sess.DetailedStatus()

	if len(ds.Plugins) != 1 {
		t.Fatalf("expected 1 coordinator workflow plugin, got %d", len(ds.Plugins))
	}
	if ds.Plugins[0].Name != coordinatorWorkflowPluginName {
		t.Fatalf("plugin name = %q, want %q", ds.Plugins[0].Name, coordinatorWorkflowPluginName)
	}

	foundReviewer := slices.Contains(ds.Agents, "reviewer")
	if !foundReviewer {
		t.Fatalf("expected configured coordinator workflow reviewer agent in %v", ds.Agents)
	}
}

func TestSession_DetailedStatus_Jobs(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	c := llm.NewClient()
	f := &fakeAdapter{name: "openai"}
	c.Register(f)

	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("gpt-5")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	exitCode := 7
	startedAt := time.Now().UTC()
	endedAt := startedAt.Add(time.Second)
	const jobID = "job_status_projection"
	const intent = "Running the test suite to find the failure"
	if err := sess.jobManager.store.Append(jobstore.Event{
		Kind:             jobstore.EventJobStarted,
		TS:               startedAt,
		JobID:            jobID,
		Type:             jobstore.JobShell,
		Command:          "go test ./...",
		Intent:           intent,
		OwnerSessionID:   sess.ID(),
		VisibleToSession: sess.ID(),
		StartedAt:        &startedAt,
	}); err != nil {
		t.Fatalf("append started event: %v", err)
	}
	if err := sess.jobManager.store.Append(jobstore.Event{
		Kind:        jobstore.EventJobFinished,
		TS:          endedAt,
		JobID:       jobID,
		Status:      jobstore.StatusCommandExitedNonzero,
		Reason:      "exit_nonzero",
		ExitCode:    &exitCode,
		EndedAt:     &endedAt,
		OutputBytes: 128,
	}); err != nil {
		t.Fatalf("append finished event: %v", err)
	}

	ds := sess.DetailedStatus()

	if len(ds.Jobs) != 1 {
		t.Fatalf("expected 1 job, got %d", len(ds.Jobs))
	}
	job := ds.Jobs[0]
	if job.JobID != jobID || job.JobType != string(jobstore.JobShell) || job.Status != string(jobstore.StatusCommandExitedNonzero) ||
		job.Reason != "exit_nonzero" || job.TranscriptRef != jobstore.ShellTranscriptRef(jobID) ||
		job.OutputBytes != 128 || job.ExitCode == nil || *job.ExitCode != exitCode {
		t.Fatalf("job status = %+v", job)
	}
	if job.Intent != intent {
		t.Fatalf("job intent = %q, want %q", job.Intent, intent)
	}
}

const wantDetailedStatusTerminalJobs = 50

func TestSession_DetailedStatus_JobsKeepsActiveAndBoundsTerminal(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	c := llm.NewClient()
	f := &fakeAdapter{name: "openai"}
	c.Register(f)

	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("gpt-5")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	base := time.Now().UTC()
	runningStartedAt := base.Add(-time.Hour)
	const runningJobID = "job_running_old"

	// Build every event up front and append it as one batch so the store fsyncs
	// once instead of ~105 times. AppendBatch assigns contiguous Seq in slice
	// order, identical to sequential Append, so Fold/sort order is unchanged.
	events := []jobstore.Event{{
		Kind:             jobstore.EventJobStarted,
		TS:               runningStartedAt,
		JobID:            runningJobID,
		Type:             jobstore.JobShell,
		Status:           jobstore.StatusRunning,
		OwnerSessionID:   sess.ID(),
		VisibleToSession: sess.ID(),
		StartedAt:        &runningStartedAt,
	}}

	for i := range wantDetailedStatusTerminalJobs + 2 {
		startedAt := base.Add(time.Duration(i) * time.Second)
		endedAt := startedAt.Add(time.Second)
		jobID := fmt.Sprintf("job_terminal_%02d", i)
		events = append(events, jobstore.Event{
			Kind:             jobstore.EventJobStarted,
			TS:               startedAt,
			JobID:            jobID,
			Type:             jobstore.JobShell,
			Status:           jobstore.StatusRunning,
			OwnerSessionID:   sess.ID(),
			VisibleToSession: sess.ID(),
			StartedAt:        &startedAt,
		}, jobstore.Event{
			Kind:        jobstore.EventJobFinished,
			TS:          endedAt,
			JobID:       jobID,
			Status:      jobstore.StatusCompleted,
			Reason:      "exit_zero",
			EndedAt:     &endedAt,
			OutputBytes: int64(i),
		})
	}

	if err := sess.jobManager.store.AppendBatch(events); err != nil {
		t.Fatalf("append job events: %v", err)
	}

	ds := sess.DetailedStatus()
	seen := map[string]JobStatusInfo{}
	terminal := 0
	for _, job := range ds.Jobs {
		seen[job.JobID] = job
		if jobstore.Status(job.Status).IsTerminal() {
			terminal++
		}
	}

	if _, ok := seen[runningJobID]; !ok {
		t.Fatalf("active job %q missing from DetailedStatus jobs: %+v", runningJobID, ds.Jobs)
	}
	if terminal != wantDetailedStatusTerminalJobs {
		t.Fatalf("terminal jobs = %d, want %d", terminal, wantDetailedStatusTerminalJobs)
	}
	if _, ok := seen["job_terminal_00"]; ok {
		t.Fatalf("oldest terminal job should be excluded from bounded DetailedStatus jobs: %+v", ds.Jobs)
	}
	if _, ok := seen[fmt.Sprintf("job_terminal_%02d", wantDetailedStatusTerminalJobs+1)]; !ok {
		t.Fatalf("newest terminal job missing from DetailedStatus jobs: %+v", ds.Jobs)
	}
}

func TestSession_DetailedStatus_JobsServesFoldWithoutReDecodingAndPreservesLiveOnStoreFault(t *testing.T) {
	// Not parallel: wraps the package-level jobstore.DecodeJournalEvent seam.
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("gpt-5")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	startedAt := time.Now().UTC().Add(-time.Minute)
	endedAt := startedAt.Add(time.Second)
	const finishedJobID = "job_finished_cached"
	if err := sess.jobManager.store.AppendBatch([]jobstore.Event{
		{
			Kind:             jobstore.EventJobStarted,
			TS:               startedAt,
			JobID:            finishedJobID,
			Type:             jobstore.JobShell,
			Command:          "go test ./pkg",
			Intent:           "intent_finished_cached",
			Task:             "task_finished_cached",
			OwnerSessionID:   sess.ID(),
			VisibleToSession: sess.ID(),
			StartedAt:        &startedAt,
		},
		{
			Kind:    jobstore.EventJobFinished,
			TS:      endedAt,
			JobID:   finishedJobID,
			Status:  jobstore.StatusCompleted,
			Reason:  "exit_zero",
			EndedAt: &endedAt,
		},
	}); err != nil {
		t.Fatalf("append finished job: %v", err)
	}

	liveRec, err := sess.jobManager.createShell(createShellOpts{
		Command:     "sleep 30",
		Description: "desc_live_running",
		Intent:      "intent_live_running",
	})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	committed, err := sess.jobManager.store.CommittedJournal(context.Background())
	if err != nil {
		t.Fatalf("CommittedJournal: %v", err)
	}
	journalPath := committed.Path
	savedJournal, err := os.ReadFile(journalPath)
	if err != nil {
		t.Fatalf("read journal backup: %v", err)
	}
	t.Cleanup(func() {
		_ = os.WriteFile(journalPath, savedJournal, 0o600)
		finishRunningTestJob(t, sess.jobManager, liveRec.JobID)
	})

	// Prime the store fold before counting decodes on an unchanged journal.
	_ = sess.DetailedStatus()

	var decoded atomic.Int64
	oldDecode := jobstore.DecodeJournalEvent
	jobstore.DecodeJournalEvent = func(data []byte, v any) error {
		decoded.Add(1)
		return oldDecode(data, v)
	}
	t.Cleanup(func() { jobstore.DecodeJournalEvent = oldDecode })

	ds := sess.DetailedStatus()
	if got := decoded.Load(); got != 0 {
		t.Fatalf("DetailedStatus on unchanged journal decoded %d events, want 0", got)
	}
	byID := make(map[string]JobStatusInfo, len(ds.Jobs))
	for _, job := range ds.Jobs {
		byID[job.JobID] = job
	}
	if got := byID[finishedJobID]; got.Command != "go test ./pkg" || got.Intent != "intent_finished_cached" || got.Task != "task_finished_cached" {
		t.Fatalf("finished job in DetailedStatus = %+v", got)
	}
	if got := byID[liveRec.JobID]; got.Status != string(jobstore.StatusRunning) || got.Command != "sleep 30" || got.Intent != "intent_live_running" {
		t.Fatalf("live job in DetailedStatus = %+v", got)
	}

	// Corrupt the on-disk journal with a newer mtime so store loading fails;
	// DetailedStatus must still surface healthy live running jobs from memory.
	if err := os.WriteFile(journalPath, []byte("{\n"), 0o600); err != nil {
		t.Fatalf("corrupt journal: %v", err)
	}
	future := time.Now().Add(time.Minute)
	if err := os.Chtimes(journalPath, future, future); err != nil {
		t.Fatalf("chtimes journal: %v", err)
	}

	afterFault := sess.DetailedStatus()
	foundLive := false
	for _, job := range afterFault.Jobs {
		if job.JobID == liveRec.JobID {
			foundLive = true
			if job.Status != string(jobstore.StatusRunning) || job.Command != "sleep 30" || job.Intent != "intent_live_running" {
				t.Fatalf("live job after store fault = %+v", job)
			}
		}
	}
	if !foundLive {
		t.Fatalf("DetailedStatus blanked live running job %q after store fault: %+v", liveRec.JobID, afterFault.Jobs)
	}
}

func TestSession_DetailedStatus_ToolsSorted(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	c := llm.NewClient()
	f := newFakeAdapter("openai")
	c.Register(f)

	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("gpt-5")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	ds := sess.DetailedStatus()

	names := make([]string, len(ds.Tools))
	for i, tool := range ds.Tools {
		names[i] = tool.Name
	}
	if !slices.IsSorted(names) {
		t.Errorf("tools not sorted: %v", names)
	}
}

// TestDetailedStatus_HookEvents_ExcludesDeadHooks verifies that /status's supported
// hook count reflects only hooks that can actually run: a hook whose handler type is
// unsupported (http) or whose matcher is an invalid regex is dispatch-time dead, so
// it must not be counted as a supported active hook. The legacy Hooks map (registered
// hooks per event) still counts them (Fix 4).
func TestDetailedStatus_HookEvents_ExcludesDeadHooks(t *testing.T) {
	t.Parallel()
	pluginDir := t.TempDir()
	metaDir := filepath.Join(pluginDir, ".claude-plugin")
	os.MkdirAll(metaDir, 0o755)
	os.WriteFile(filepath.Join(metaDir, "plugin.json"),
		[]byte(`{"name": "dead-hook-test"}`), 0o644)
	hooksDir := filepath.Join(pluginDir, "hooks")
	os.MkdirAll(hooksDir, 0o755)
	// PreToolUse: ONLY an http handler (never executes → dispatch-time dead).
	// PostToolUse: a command handler with an invalid-regex matcher (skipped at dispatch).
	os.WriteFile(filepath.Join(hooksDir, "hooks.json"), []byte(`{
		"hooks": {
			"PreToolUse":  [{"matcher": "*", "hooks": [{"type": "http", "url": "http://example"}]}],
			"PostToolUse": [{"matcher": "(", "hooks": [{"type": "command", "command": "echo x", "timeout": 5}]}]
		}
	}`), 0o644)

	dir := t.TempDir()
	c := llm.NewClient()
	f := newFakeAdapter("openai")
	c.Register(f)

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5"),
		execenv.NewLocalExecutionEnvironment(dir),
		SessionConfig{PluginDirs: []string{pluginDir}})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	ds := sess.DetailedStatus()

	// Neither dead hook may surface as a supported active hook.
	for _, he := range ds.HookEvents {
		if !he.Supported {
			continue
		}
		if he.Event == plugin.HookPreToolUse {
			t.Errorf("PreToolUse has only an http (unsupported-type) handler; it must not be a supported active hook (got Count=%d)", he.Count)
		}
		if he.Event == plugin.HookPostToolUse {
			t.Errorf("PostToolUse's only handler has an invalid matcher; it must not be a supported active hook (got Count=%d)", he.Count)
		}
	}
}

// TestDetailedStatus_HookEvents verifies that DetailedStatus.HookEvents lists
// supported hook events with their tier and count, and lists recognized-but-
// unsupported events with Supported=false, Count=0, Tier="reserved-placeholder".
// Both kinds are merged into one list in event-name order, and plugin agents are
// listed in name order.
// The legacy Hooks map is preserved for backward compatibility.
func TestDetailedStatus_HookEvents(t *testing.T) {
	t.Parallel()
	// Build a plugin dir with PreToolUse (supported) and "Setup" and
	// "ConfigChange" (recognized but not fired by evener — reserved-placeholder).
	// ConfigChange sorts before the supported PreToolUse.
	pluginDir := t.TempDir()
	metaDir := filepath.Join(pluginDir, ".claude-plugin")
	os.MkdirAll(metaDir, 0o755)
	os.WriteFile(filepath.Join(metaDir, "plugin.json"),
		[]byte(`{"name": "hook-diag-test"}`), 0o644)
	hooksDir := filepath.Join(pluginDir, "hooks")
	os.MkdirAll(hooksDir, 0o755)
	os.WriteFile(filepath.Join(hooksDir, "hooks.json"), []byte(`{
		"hooks": {
			"PreToolUse": [{"matcher": "*", "hooks": [{"type": "command", "command": "echo ok", "timeout": 5}]}],
			"Setup":      [{"matcher": "*", "hooks": [{"type": "command", "command": "echo setup", "timeout": 5}]}],
			"ConfigChange": [{"matcher": "*", "hooks": [{"type": "command", "command": "echo config", "timeout": 5}]}]
		}
	}`), 0o644)
	agentsDir := filepath.Join(pluginDir, "agents")
	os.MkdirAll(agentsDir, 0o755)
	for _, name := range []string{"golf", "alpha", "echo", "bravo", "foxtrot"} {
		os.WriteFile(filepath.Join(agentsDir, name+".md"),
			[]byte("---\nname: "+name+"\ndescription: ordering fixture\n---\nBody\n"), 0o644)
	}

	dir := t.TempDir()
	c := llm.NewClient()
	f := newFakeAdapter("openai")
	c.Register(f)

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5"),
		execenv.NewLocalExecutionEnvironment(dir),
		SessionConfig{PluginDirs: []string{pluginDir}})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	ds := sess.DetailedStatus()

	// HookEvents should include PreToolUse as supported/claude-compatible-subset.
	var foundSupported, foundUnsupported bool
	for _, he := range ds.HookEvents {
		switch he.Event {
		case plugin.HookPreToolUse:
			if he.Count < 1 {
				t.Errorf("HookEvents PreToolUse count = %d, want ≥ 1", he.Count)
			}
			if !he.Supported {
				t.Errorf("PreToolUse: Supported = false, want true")
			}
			if he.Tier != "claude-compatible-subset" {
				t.Errorf("PreToolUse: Tier = %q, want claude-compatible-subset", he.Tier)
			}
			if he.Count < 1 {
				t.Errorf("PreToolUse: Count = %d, want ≥ 1", he.Count)
			}
			foundSupported = true
		case "Setup":
			if he.Supported {
				t.Errorf("Setup: Supported = true, want false")
			}
			if he.Tier != "reserved-placeholder" {
				t.Errorf("Setup: Tier = %q, want reserved-placeholder", he.Tier)
			}
			if he.Count != 0 {
				t.Errorf("Setup: Count = %d, want 0", he.Count)
			}
			foundUnsupported = true
		}
	}
	if !foundSupported {
		t.Error("HookEvents missing PreToolUse (supported)")
	}
	if !foundUnsupported {
		t.Error("HookEvents missing Setup (unsupported/reserved-placeholder)")
	}
	var order []plugin.HookEvent
	for _, he := range ds.HookEvents {
		order = append(order, he.Event)
	}
	if want := []plugin.HookEvent{"ConfigChange", plugin.HookPreToolUse, "Setup"}; !slices.Equal(order, want) {
		t.Errorf("HookEvents order = %v, want %v", order, want)
	}
	if !slices.Contains(ds.Agents, "hook-diag-test:golf") || !slices.IsSorted(ds.Agents) {
		t.Errorf("agents = %v, want the plugin's agents included and all names in order", ds.Agents)
	}
}

// TestLoadSessionDelegateStatus_OversizedDelegateJournalLineDegradesWithDiagnosticInsteadOfFailing
// asserts an oversized delegates.jsonl line does not hard-fail the
// chat/transcript view for every session sharing that root -- live or
// historical -- on a single corrupt line: the posture is "loud but
// CONTAINED". LoadSessionDelegateStatus must not fail, and must carry a
// diagnosed error (with file + line info) rather than propagating
// ErrLineTooLong unclassified or swallowing it silently.
func TestLoadSessionDelegateStatus_OversizedDelegateJournalLineDegradesWithDiagnosticInsteadOfFailing(t *testing.T) {
	stateDir := t.TempDir()
	rootID := "oversizedelegateroot"
	writePastDelegates(t, stateDir, rootID, pastStableDescriptor(rootID, "child1", "a task long enough to exceed a tiny test line cap"))
	savePastActivityMeta(t, stateDir, rootID, "Root")

	// Inject a small MaxLineBytes so this test's fixture doesn't need an
	// actual 128 MiB line to trip delegatestore's package default -- same
	// established pattern as
	// TestLoadSessionJobActivityTree_PathologicalLineErrorsLoudlyNotSilently,
	// this test is about the CONTAINMENT property, not re-proving the cap
	// fires (delegatestore's own tests already do that).
	original := scanDelegateJournal
	scanDelegateJournal = func(ctx context.Context, path string, fromOffset int64, limits delegatestore.ScanLimits) ([]delegatestore.Event, int64, delegatestore.ReadDiagnostics, error) {
		limits.MaxLineBytes = 20
		return original(ctx, path, fromOffset, limits)
	}
	defer func() { scanDelegateJournal = original }()

	status, diagnostics, err := LoadSessionDelegateStatus(context.Background(), stateDir, rootID, mustSessionMetaForTest(t, stateDir, rootID))
	if err != nil {
		t.Fatalf("LoadSessionDelegateStatus: %v, want nil error -- an oversized delegate journal line must degrade, not fail the whole ThreadRead RPC this feeds", err)
	}
	if len(status) != 0 {
		t.Fatalf("status = %+v, want empty (nothing is safely decodable once a line in the shared journal exceeds the cap)", status)
	}
	found := false
	for _, d := range diagnostics {
		if strings.Contains(d, "delegates.jsonl") && strings.Contains(d, "line") {
			found = true
		}
	}
	if !found {
		t.Fatalf("diagnostics = %v, want one identifying the oversized delegates.jsonl line (file + line info), visible rather than silently dropped", diagnostics)
	}
}

func TestSessionOwnsDelegateCancellationDuringJournalFold(t *testing.T) {
	stateDir := t.TempDir()
	ownerID := "02wMz5Txv1C3Hut0M8GCeC"
	childID := "02wMz5Txv1C3Hut0M8GCeD"
	writePastDelegates(t, stateDir, ownerID, pastStableDescriptor(ownerID, childID, "inspect ownership"))
	savePastActivityMeta(t, stateDir, ownerID, "Owner")
	synctest.Test(t, func(t *testing.T) {
		started, release := make(chan struct{}), make(chan struct{})
		original := scanDelegateJournal
		scanDelegateJournal = func(ctx context.Context, path string, fromOffset int64, limits delegatestore.ScanLimits) ([]delegatestore.Event, int64, delegatestore.ReadDiagnostics, error) {
			close(started)
			<-release
			return original(ctx, path, fromOffset, limits)
		}
		defer func() { scanDelegateJournal = original }()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { _, err := SessionOwnsDelegate(ctx, stateDir, ownerID, childID); done <- err }()
		<-started
		cancel()
		synctest.Wait()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("ownership error=%v, want cancellation", err)
			}
		default:
			t.Error("ownership caller still waits for the journal fold after cancellation")
		}
		close(release)
		synctest.Wait()
		owned, err := SessionOwnsDelegate(context.Background(), stateDir, ownerID, childID)
		if err != nil || !owned {
			t.Errorf("shared fold lost healthy caller's result: owned=%v, err=%v", owned, err)
		}
	})
}

func TestSessionOwnsDelegateVerifiesRootOwnerAndImmediateParent(t *testing.T) {
	t.Parallel()
	const rootID = "02wMz5Txv1C3Hut0M8GCeC"
	const parentID = "02wMz5Txv1C3Hut0M8GCeD"
	const childID = "02wMz5Txv1C3Hut0M8GCeE"
	const siblingID = "02wMz5Txv1C3Hut0M8GCeF"
	stateDir := t.TempDir()
	parent := pastStableDescriptor(rootID, parentID, "parent task")
	child := pastStableDescriptor(rootID, childID, "nested task")
	child.ParentDelegateID = "dlg_" + parentID
	sibling := pastStableDescriptor(rootID, siblingID, "sibling task")
	writePastDelegates(t, stateDir, rootID, parent, child, sibling)
	savePastActivityMeta(t, stateDir, rootID, "root")
	savePastActivityMetaWithTreeRevision(t, stateDir, parentID, "parent", rootID, 1)
	savePastActivityMetaWithTreeRevision(t, stateDir, siblingID, "sibling", rootID, 1)
	for _, tc := range []struct {
		parent, child string
		want          bool
	}{
		{rootID, parentID, true}, {parentID, childID, true}, {rootID, childID, false}, {siblingID, childID, false},
	} {
		t.Run(tc.parent+"/"+tc.child, func(t *testing.T) {
			got, err := SessionOwnsDelegate(t.Context(), stateDir, tc.parent, tc.child)
			if err != nil || got != tc.want {
				t.Fatalf("owned=%v error=%v, want %v", got, err, tc.want)
			}
		})
	}
}

// SessionOwnedDelegateIDs lists the sessions below a session in its tree: the
// whole tree for a root, the subtree under a subagent's own delegate for a
// subagent, never the session itself, and never a row the root does not own
// nor one whose parentage runs through such a row. The foreign row hangs
// under a root-owned delegate, so only the ownership rule keeps it out.
func TestSessionOwnedDelegateIDs_ListsDescendantSessionsTheRootOwns(t *testing.T) {
	t.Parallel()
	const rootID = "02wMz5Txv1C3Hut0M8GCeG"
	const aID = "02wMz5Txv1C3Hut0M8GCeH"
	const bID = "02wMz5Txv1C3Hut0M8GCeI"
	const cID = "02wMz5Txv1C3Hut0M8GCeJ"
	const dID = "02wMz5Txv1C3Hut0M8GCeK"
	const foreignOwnerID = "02wMz5Txv1C3Hut0M8GCeL"
	const foreignID = "02wMz5Txv1C3Hut0M8GCeM"
	const underForeignID = "02wMz5Txv1C3Hut0M8GCeN"
	stateDir := t.TempDir()
	under := func(descriptor delegatestore.Descriptor, parentID string) delegatestore.Descriptor {
		descriptor.ParentDelegateID = "dlg_" + parentID
		return descriptor
	}
	writePastDelegates(t, stateDir, rootID,
		pastStableDescriptor(rootID, aID, "a"),
		under(pastStableDescriptor(rootID, bID, "b"), aID),
		under(pastStableDescriptor(rootID, cID, "c"), bID),
		pastStableDescriptor(rootID, dID, "d"),
		under(pastStableDescriptor(foreignOwnerID, foreignID, "foreign"), aID),
		under(pastStableDescriptor(rootID, underForeignID, "under foreign"), foreignID),
	)
	for _, id := range []string{aID, bID, cID} {
		savePastActivityMetaWithTreeRevision(t, stateDir, id, id, rootID, 1)
	}
	for _, tc := range []struct {
		name      string
		sessionID string
		want      []string
	}{
		{name: "root", sessionID: rootID, want: []string{aID, bID, cID, dID}},
		{name: "subagent a", sessionID: aID, want: []string{bID, cID}},
		{name: "subagent b", sessionID: bID, want: []string{cID}},
		{name: "leaf c", sessionID: cID, want: nil},
	} {
		got, err := SessionOwnedDelegateIDs(t.Context(), stateDir, tc.sessionID)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !slices.Equal(got, tc.want) {
			t.Fatalf("%s: descendant sessions = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// cancelAfterFoldWait reports the context canceled once a caller has started
// waiting on Done: the journal fold waits on Done for its result, so the
// cancellation lands after the fold however often the fold checks Err first.
type cancelAfterFoldWait struct {
	context.Context
	waited bool
}

func (ctx *cancelAfterFoldWait) Done() <-chan struct{} {
	ctx.waited = true
	return ctx.Context.Done()
}

func (ctx *cancelAfterFoldWait) Err() error {
	if ctx.waited {
		return context.Canceled
	}
	return ctx.Context.Err()
}

// A force-stop that gives up after the journal fold gets its cancellation back
// rather than a walk's result.
func TestSessionOwnedDelegateIDs_HonorsCancellationAfterTheFold(t *testing.T) {
	t.Parallel()
	const rootID = "02wMz5Txv1C3Hut0M8GCeP"
	const childID = "02wMz5Txv1C3Hut0M8GCeQ"
	stateDir := t.TempDir()
	writePastDelegates(t, stateDir, rootID, pastStableDescriptor(rootID, childID, "child"))
	ctx := &cancelAfterFoldWait{Context: t.Context()}
	if ids, err := SessionOwnedDelegateIDs(ctx, stateDir, rootID); !errors.Is(err, context.Canceled) {
		t.Fatalf("SessionOwnedDelegateIDs after cancellation = %v, %v; want context.Canceled", ids, err)
	}
}

// A subagent's own thread lists the delegates in its subtree, as a root's
// thread lists its whole tree: a transcript opened on the subagent then has a
// roster entry for every subagent row it shows. Rows keep the tree's owner and
// root (the root session), so only the membership is per session.
func TestSessionDelegateStatus_SubagentListsItsOwnSubtree(t *testing.T) {
	t.Parallel()
	tree := newRealDelegateTree(t, nil)
	rootID := tree.s.ID()
	middleID := tree.parent.ChildSessionID
	delegateIDs := func(rows []DelegateStatusInfo) []string {
		ids := make([]string, 0, len(rows))
		for _, row := range rows {
			ids = append(ids, row.DelegateID)
		}
		return ids
	}
	wholeTree := []string{tree.parent.DelegateID, tree.grandchildID}
	slices.Sort(wholeTree)
	for _, tc := range []struct {
		name      string
		sessionID string
		live      *Session
		want      []string
	}{
		{name: "root lists the whole tree", sessionID: rootID, live: tree.s, want: wholeTree},
		{name: "middle subagent lists its child", sessionID: middleID, live: tree.parentRuntime, want: []string{tree.grandchildID}},
		{name: "leaf subagent lists nothing", sessionID: tree.grandchildSessionID, live: tree.grandchildRuntime, want: []string{}},
	} {
		cold, _, err := LoadSessionDelegateStatus(t.Context(), tree.s.StateDir(), tc.sessionID, mustSessionMetaForTest(t, tree.s.StateDir(), tc.sessionID))
		if err != nil {
			t.Fatalf("%s: cold status: %v", tc.name, err)
		}
		if got := delegateIDs(cold); !slices.Equal(got, tc.want) {
			t.Fatalf("%s: cold delegates = %v, want %v", tc.name, got, tc.want)
		}
		live := tc.live.DetailedStatus().Delegates
		if got := delegateIDs(live); !slices.Equal(got, tc.want) {
			t.Fatalf("%s: live delegates = %v, want %v", tc.name, got, tc.want)
		}
		for _, row := range append(cold, live...) {
			if row.OwnerSessionID != rootID || row.RootSessionID != rootID {
				t.Fatalf("%s: row %s owner/root = %s/%s, want the tree root %s", tc.name, row.DelegateID, row.OwnerSessionID, row.RootSessionID, rootID)
			}
		}
	}
}
