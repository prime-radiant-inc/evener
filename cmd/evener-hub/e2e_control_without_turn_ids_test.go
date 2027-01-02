package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/internal/e2ecap"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm/registry"
	"primeradiant.com/evener/test/e2e/fakellm"
)

func localInstanceIDForTestRef(ref string) string {
	parsed, err := appwire.ParseRef(ref)
	if err == nil && parsed.SourceID == "local" {
		return parsed.ThreadID
	}
	return strings.TrimPrefix(ref, "local:")
}

// The rule under test: control mutations do not name turns. Steer, queue, stop,
// drain and promote carry no expectedTurnId at any layer, because what such a
// field asserts -- "the session is still in the state I saw" -- is not what any
// of those buttons means, and asserting it can only ever turn a success into a
// refusal. The preconditions that remain are the ones that name a real object:
// clientMutationId everywhere, expectedQueueRevision on drain, expectedEntryId
// on promote and cancel. Stop's precondition is the session's wire state.
//
// Everything here runs against a real evener-hub process, the real evener daemon it
// spawns, and the real AppWire socket, because that is the only place the rule
// exists as one piece. The rule spans a Go type, a hand-written validator list,
// three wire layers and a TypeScript client, and neither compiler can see
// across that seam: a client omitting a field a daemon still requires type-checks
// on both sides and fails only on the wire.
//
// The provider is fakellm -- a scripted HTTP provider, not a stub of anything
// evener owns -- so a turn stays in flight for exactly as long as a test declines
// to answer the model call. No credential, no network, no pacing prompt.

// TestE2E_StopCancelsWhateverIsRunningAndNamesIt is the first half of the rule:
// a client that cannot name the running turn -- every client, now -- can still
// stop it, and learns from the receipt what it stopped.
//
// The three claims are separable, and each has its own way of failing:
// the mutation is accepted (a restored expectedTurnId precondition refuses it),
// the receipt names the turn actually cancelled (a fence that recorded no
// target returns an empty id), and the session really stops (a receipt is not
// evidence -- the turn is held at the model call, so only cancellation can end
// it, and the durable transcript is where that shows up).
func TestE2E_StopCancelsWhateverIsRunningAndNamesIt(t *testing.T) {
	stack, provider := startE2EHubStack(t)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	client := stack.dialRPC(ctx, t)
	ref := startLiveThread(ctx, t, client, stack, "EVENER-E2E-STOP-UNNAMED-OPENING")

	// Hold round 1 open. The turn can now end only by cancellation.
	if _, err := provider.Next(ctx.Done()); err != nil {
		t.Fatalf("waiting for the session's first model request: %v", err)
	}
	running := awaitActiveTurn(ctx, t, client, ref, "")

	receipt, err := clientRequest[appwire.TurnInterruptResponse](ctx, client, appwire.MethodTurnInterrupt, appwire.TurnInterruptParams{
		Ref:                ref,
		ClientMutationID:   newMutationID(t),
		ExpectedInstanceID: localInstanceIDForTestRef(ref),
	})
	if err != nil {
		t.Fatalf("turn/interrupt carrying no turn id was refused against running turn %q: %v", running, err)
	}
	if receipt.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("turn/interrupt disposition = %q, want %q", receipt.Receipt.Disposition, appwire.MutationDispositionApplied)
	}
	if receipt.Receipt.TurnID != running {
		t.Fatalf("the receipt names turn %q, but the session was running %q: a client that did not name the turn learns nothing about what it stopped",
			receipt.Receipt.TurnID, running)
	}

	awaitThread(ctx, t, client, ref, "the session to stop", func(thread appwire.Thread) bool {
		return thread.Evener.ActiveTurnID == "" && thread.Status.Type != appwire.ThreadStatusActive
	})
	awaitTurnStatus(ctx, t, client, ref, running, "interrupted")
}

// TestE2E_ASendThatRacedAStopStillRuns is the second half of the rule, in the
// only form the live stack can actually hold still.
//
// Dropping expectedTurnId made turn/queue acceptable against a session with no
// running turn, which is what a Send that raced a Stop becomes: the Stop settles
// the session IDLE (an interrupted turn clears the pending-ask set, unlike a
// turn that ends by communicating) and the follow-up the client had already
// dispatched arrives with nothing running to consume it. Accepting it is right.
// Accepting it and then never running it is a message the user watched leave
// the composer and never saw again -- the same silent loss as a refused Stop,
// wearing an Applied receipt.
//
// So the assertion is at the model boundary, not the receipt: the queued text
// has to show up in a real model request. And the Stop aimed at the turn that
// wakes has to land, because a session woken by a message the user is already
// regretting is exactly when Stop gets pressed again.
//
// What this test deliberately does NOT claim: that the Stop lands while the
// durable store still names no turn. That window is real -- Session.WireState
// reports an idle session with queued work as processing, and Stop's
// precondition reads that rather than State() -- but it is at most a few
// milliseconds wide from a client, because accepting the queue now wakes the
// session immediately. Measured across all three wake paths (queued input, goal
// continuation, job notification) the daemon publishes a durable turn id within
// ~10ms, so no client-driven fixture can hold it open. That precondition is
// pinned where it can be: agent's TestStopIsHonestAboutAQueuedMessage.
func TestE2E_ASendThatRacedAStopStillRuns(t *testing.T) {
	stack, provider := startE2EHubStack(t)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	client := stack.dialRPC(ctx, t)
	ref := startLiveThread(ctx, t, client, stack, "EVENER-E2E-RACED-SEND-OPENING")

	const followUpText = "EVENER-E2E-RACED-SEND-FOLLOWUP"

	if _, err := provider.Next(ctx.Done()); err != nil {
		t.Fatalf("waiting for the session's first model request: %v", err)
	}
	stopped := awaitActiveTurn(ctx, t, client, ref, "")

	if _, err := clientRequest[appwire.TurnInterruptResponse](ctx, client, appwire.MethodTurnInterrupt, appwire.TurnInterruptParams{
		Ref:                ref,
		ClientMutationID:   newMutationID(t),
		ExpectedInstanceID: localInstanceIDForTestRef(ref),
	}); err != nil {
		t.Fatalf("turn/interrupt against running turn %q: %v", stopped, err)
	}
	awaitThread(ctx, t, client, ref, "the interrupted session to settle", func(thread appwire.Thread) bool {
		return thread.Evener.ActiveTurnID == "" && thread.Status.Type != appwire.ThreadStatusActive
	})

	// The Send that was already in flight when the user pressed Stop. The
	// composer routes it to turn/queue because it believed a turn was running,
	// and the daemon no longer refuses that just because the turn has ended.
	receipt, err := clientRequest[appwire.TurnQueueResponse](ctx, client, appwire.MethodTurnQueue, appwire.TurnQueueParams{
		Ref:                ref,
		ClientMutationID:   newMutationID(t),
		ExpectedInstanceID: localInstanceIDForTestRef(ref),
		Input:              []appwire.InputItem{{Type: "text", Text: followUpText}},
	})
	if err != nil {
		t.Fatalf("turn/queue against a session whose turn had just been stopped: %v", err)
	}
	if receipt.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("turn/queue disposition = %q, want %q", receipt.Receipt.Disposition, appwire.MutationDispositionApplied)
	}

	// Bounded well inside the test's deadline: a message nothing wakes for is
	// never going to arrive, and that must read as this assertion failing rather
	// than as the package timing out.
	runCtx, cancelRun := context.WithTimeout(ctx, 45*time.Second)
	defer cancelRun()
	woken, err := provider.Next(runCtx.Done())
	if err != nil {
		t.Fatalf("THE QUEUED MESSAGE WAS ACCEPTED AND NEVER RAN: nothing woke the session after turn/queue: %v", err)
	}
	if !woken.Contains(followUpText) {
		t.Fatalf("a turn ran but does not carry the queued message %q; messages:\n%s", followUpText, strings.Join(woken.Texts(), "\n"))
	}

	// And Stop still reaches the turn the queued message woke.
	wokenTurn := awaitActiveTurn(ctx, t, client, ref, stopped)
	stopReceipt, err := clientRequest[appwire.TurnInterruptResponse](ctx, client, appwire.MethodTurnInterrupt, appwire.TurnInterruptParams{
		Ref:                ref,
		ClientMutationID:   newMutationID(t),
		ExpectedInstanceID: localInstanceIDForTestRef(ref),
	})
	if err != nil {
		t.Fatalf("turn/interrupt against the woken turn %q: %v", wokenTurn, err)
	}
	if stopReceipt.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("turn/interrupt disposition = %q, want %q", stopReceipt.Receipt.Disposition, appwire.MutationDispositionApplied)
	}
	awaitTurnStatus(ctx, t, client, ref, wokenTurn, "interrupted")
}

// TestE2E_SteerWithNoTurnIDReachesTheModelAndTheTranscript pins the delivery
// half of a steer that names no turn. A receipt says the daemon accepted the
// mutation; the next model request is what proves the running loop consumed it,
// and the durable transcript is what proves a user reading the session back
// sees it. A test that stops at the receipt asserts only that the daemon said
// yes.
func TestE2E_SteerWithNoTurnIDReachesTheModelAndTheTranscript(t *testing.T) {
	stack, provider := startE2EHubStack(t)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	client := stack.dialRPC(ctx, t)
	ref := startLiveThread(ctx, t, client, stack, "EVENER-E2E-STEER-DELIVERY-OPENING")

	const steerText = "EVENER-E2E-STEER-DELIVERY-TEXT"

	round1, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatalf("waiting for the session's first model request: %v", err)
	}
	running := awaitActiveTurn(ctx, t, client, ref, "")

	receipt, err := clientRequest[appwire.TurnSteerResponse](ctx, client, appwire.MethodTurnSteer, appwire.TurnSteerParams{
		Ref:                ref,
		ClientMutationID:   newMutationID(t),
		ExpectedInstanceID: localInstanceIDForTestRef(ref),
		Input:              []appwire.InputItem{{Type: "text", Text: steerText}},
	})
	if err != nil {
		t.Fatalf("turn/steer carrying no turn id was refused against running turn %q: %v", running, err)
	}
	if receipt.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("turn/steer disposition = %q, want %q", receipt.Receipt.Disposition, appwire.MutationDispositionApplied)
	}

	// Steering is injected between the tool round and the next model call
	// (agent/session_tool_round.go), so round 2 is where delivery becomes visible.
	round1.RespondToolCall("read_file", map[string]any{"file_path": stack.readableFile})
	round2, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatalf("waiting for the model request after the tool round: %v", err)
	}
	if !round2.Contains(steerText) {
		t.Fatalf("the steer never reached the model: the request after the tool round does not carry %q; messages:\n%s",
			steerText, strings.Join(round2.Texts(), "\n"))
	}

	turnID := awaitSteeringItem(ctx, t, client, ref, steerText)
	if turnID != running {
		t.Fatalf("the steer landed in the transcript under turn %q, but the running turn was %q", turnID, running)
	}

	round2.RespondToolCall("communicate", communicateArgs("steered turn done"))
}

// TestE2E_SteerLandsInTheNextTurnWhenItsTurnEnded is the case the deleted
// precondition made impossible: the turn a steer was aimed at is over by the
// time the steer arrives. Under expectedTurnId that was a Conflict and the
// user's words were dropped on the floor; the rule now is that the intent
// applies as soon as possible instead of bouncing, so the steer opens the next
// turn rather than failing.
//
// The end of the opening turn is what makes the window deterministic: the
// session has demonstrably settled before the steer is sent, so there is no
// turn for it to name and no race to lose.
func TestE2E_SteerLandsInTheNextTurnWhenItsTurnEnded(t *testing.T) {
	stack, provider := startE2EHubStack(t)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	client := stack.dialRPC(ctx, t)
	ref := startLiveThread(ctx, t, client, stack, "EVENER-E2E-LATE-STEER-OPENING")

	const steerText = "EVENER-E2E-LATE-STEER-TEXT"

	round1, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatalf("waiting for the session's first model request: %v", err)
	}
	endedTurn := awaitActiveTurn(ctx, t, client, ref, "")
	round1.RespondToolCall("communicate", communicateArgs("opening turn done"))
	awaitThread(ctx, t, client, ref, "the opening turn to end", func(thread appwire.Thread) bool {
		return thread.Evener.ActiveTurnID == "" && thread.Status.Type != appwire.ThreadStatusActive
	})

	receipt, err := clientRequest[appwire.TurnSteerResponse](ctx, client, appwire.MethodTurnSteer, appwire.TurnSteerParams{
		Ref:                ref,
		ClientMutationID:   newMutationID(t),
		ExpectedInstanceID: localInstanceIDForTestRef(ref),
		Input:              []appwire.InputItem{{Type: "text", Text: steerText}},
	})
	if err != nil {
		t.Fatalf("A STEER BOUNCED BECAUSE ITS TURN ENDED: turn/steer after turn %q settled: %v", endedTurn, err)
	}
	if receipt.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("turn/steer disposition = %q, want %q", receipt.Receipt.Disposition, appwire.MutationDispositionApplied)
	}

	// Accepting a steer nobody drains loses it more quietly than the rejection
	// it replaced (Session.wakeForPendingSteering), so the next model request is
	// the assertion that matters. Bounded well inside the test's own deadline:
	// an undelivered steer means no request is ever coming, and that must read
	// as this assertion failing rather than as the package timing out.
	deliveryCtx, cancelDelivery := context.WithTimeout(ctx, 45*time.Second)
	defer cancelDelivery()
	next, err := provider.Next(deliveryCtx.Done())
	if err != nil {
		t.Fatalf("the steer was accepted but no turn ever ran to deliver it: %v", err)
	}
	if !next.Contains(steerText) {
		t.Fatalf("the turn the steer woke does not carry %q; messages:\n%s", steerText, strings.Join(next.Texts(), "\n"))
	}

	landedIn := awaitSteeringItem(ctx, t, client, ref, steerText)
	if landedIn == endedTurn {
		t.Fatalf("the steer was folded back into the turn that had already ended (%q); it must open a later turn", endedTurn)
	}

	next.RespondToolCall("communicate", communicateArgs("late steer done"))
}

// TestE2E_SteerAfterAStopReachesTheModelAndTheTranscript is the same rule when
// the turn ended because the user pressed Stop rather than because the model
// finished, which is the shape the live turn-control e2e exercises and the one
// issue #710 was reported from: the steer was Applied and then vanished --
// never delivered, never a steering item in the transcript a user reads back.
//
// A Stop parks pending user steering (#174) so the steer it cancelled is not
// delivered anyway. A steer typed AFTER the Stop is not that steer; it is the
// user asking for something new, and it has to run.
//
// The stack is fakellm, so this gates the rule the live test only corroborates.
func TestE2E_SteerAfterAStopReachesTheModelAndTheTranscript(t *testing.T) {
	stack, provider := startE2EHubStack(t)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	client := stack.dialRPC(ctx, t)
	ref := startLiveThread(ctx, t, client, stack, "EVENER-E2E-STEER-AFTER-STOP-OPENING")

	const steerText = "EVENER-E2E-STEER-AFTER-STOP-TEXT"

	// Hold round 1 open so the turn can end only by cancellation.
	if _, err := provider.Next(ctx.Done()); err != nil {
		t.Fatalf("waiting for the session's first model request: %v", err)
	}
	stopped := awaitActiveTurn(ctx, t, client, ref, "")

	if _, err := clientRequest[appwire.TurnInterruptResponse](ctx, client, appwire.MethodTurnInterrupt, appwire.TurnInterruptParams{
		Ref:                ref,
		ClientMutationID:   newMutationID(t),
		ExpectedInstanceID: localInstanceIDForTestRef(ref),
	}); err != nil {
		t.Fatalf("turn/interrupt against running turn %q: %v", stopped, err)
	}
	awaitThread(ctx, t, client, ref, "the interrupted session to settle", func(thread appwire.Thread) bool {
		return thread.Evener.ActiveTurnID == "" && thread.Status.Type != appwire.ThreadStatusActive
	})
	awaitTurnStatus(ctx, t, client, ref, stopped, "interrupted")

	receipt, err := clientRequest[appwire.TurnSteerResponse](ctx, client, appwire.MethodTurnSteer, appwire.TurnSteerParams{
		Ref:                ref,
		ClientMutationID:   newMutationID(t),
		ExpectedInstanceID: localInstanceIDForTestRef(ref),
		Input:              []appwire.InputItem{{Type: "text", Text: steerText}},
	})
	if err != nil {
		t.Fatalf("turn/steer after turn %q was stopped: %v", stopped, err)
	}
	if receipt.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("turn/steer disposition = %q, want %q", receipt.Receipt.Disposition, appwire.MutationDispositionApplied)
	}

	// Bounded well inside the test's own deadline: a steer nothing wakes for is
	// never going to arrive, and that must read as this assertion failing
	// rather than as the package timing out.
	deliveryCtx, cancelDelivery := context.WithTimeout(ctx, 45*time.Second)
	defer cancelDelivery()
	next, err := provider.Next(deliveryCtx.Done())
	if err != nil {
		t.Fatalf("THE STEER WAS ACCEPTED AND NEVER RAN: no turn ever woke to deliver it after the Stop: %v", err)
	}
	if !next.Contains(steerText) {
		t.Fatalf("the turn the steer woke does not carry %q; messages:\n%s", steerText, strings.Join(next.Texts(), "\n"))
	}

	landedIn := awaitSteeringItem(ctx, t, client, ref, steerText)
	if landedIn == stopped {
		t.Fatalf("the steer was folded into the stopped turn %q instead of a later one", stopped)
	}

	next.RespondToolCall("communicate", communicateArgs("steer after stop done"))
}

// TestE2E_QueuePreconditionsStillRefuseAStaleClient verifies that
// expectedQueueRevision on drainAsSteer refuses a client working from a stale
// queue snapshot so it never blindly steers messages queued since its read,
// while expectedEntryId on promoteQueuedAsSteer names one specific message and
// never steers another message in its place once consumed.
func TestE2E_QueuePreconditionsStillRefuseAStaleClient(t *testing.T) {
	stack, provider := startE2EHubStack(t)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	client := stack.dialRPC(ctx, t)
	ref := startLiveThread(ctx, t, client, stack, "EVENER-E2E-PRECONDITION-OPENING")

	round1, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatalf("waiting for the session's first model request: %v", err)
	}
	awaitActiveTurn(ctx, t, client, ref, "")

	first, err := clientRequest[appwire.TurnQueueResponse](ctx, client, appwire.MethodTurnQueue, appwire.TurnQueueParams{
		Ref:                ref,
		ClientMutationID:   newMutationID(t),
		ExpectedInstanceID: localInstanceIDForTestRef(ref),
		Input:              []appwire.InputItem{{Type: "text", Text: "EVENER-E2E-QUEUED-FIRST"}},
	})
	if err != nil {
		t.Fatalf("turn/queue (first): %v", err)
	}
	staleSnapshot := awaitQueueDepth(ctx, t, client, ref, 1)
	if len(first.Receipt.QueueEntryIDs) != 1 {
		t.Fatalf("turn/queue receipt named %d queue entries, want 1", len(first.Receipt.QueueEntryIDs))
	}
	staleEntryID := first.Receipt.QueueEntryIDs[0]

	second, err := clientRequest[appwire.TurnQueueResponse](ctx, client, appwire.MethodTurnQueue, appwire.TurnQueueParams{
		Ref:                ref,
		ClientMutationID:   newMutationID(t),
		ExpectedInstanceID: localInstanceIDForTestRef(ref),
		Input:              []appwire.InputItem{{Type: "text", Text: "EVENER-E2E-QUEUED-SECOND"}},
	})
	if err != nil {
		t.Fatalf("turn/queue (second): %v", err)
	}
	current := awaitQueueDepth(ctx, t, client, ref, 2)
	if current.Revision == staleSnapshot.Revision {
		t.Fatalf("the queue revision did not move across two queued messages (%d); a stale snapshot cannot be tested",
			current.Revision)
	}

	// --- drainAsSteer against a revision that has moved on --------------------
	_, err = clientRequest[appwire.TurnDrainAsSteerResponse](ctx, client, appwire.MethodTurnDrainAsSteer, appwire.TurnDrainAsSteerParams{
		Ref:                   ref,
		ClientMutationID:      newMutationID(t),
		ExpectedInstanceID:    localInstanceIDForTestRef(ref),
		ExpectedQueueRevision: staleSnapshot.Revision,
	})
	var wire appwire.WireError
	if !errors.As(err, &wire) || wire.Code != appwire.CodeConflict {
		t.Fatalf("turn/drainAsSteer with expectedQueueRevision %d while queue is at %d: err=%v, want CodeConflict",
			staleSnapshot.Revision, current.Revision, err)
	}
	awaitQueueDepth(ctx, t, client, ref, 2)

	// --- promoteQueuedAsSteer against an entry that has been consumed ---------
	// Cancelling the head is how a real client's snapshot goes stale without the
	// depth changing under it: index 0 now names a different message.
	if _, err := clientRequest[appwire.TurnCancelQueuedResponse](ctx, client, appwire.MethodTurnCancelQueued, appwire.TurnCancelQueuedParams{
		Ref:                ref,
		ClientMutationID:   newMutationID(t),
		ExpectedInstanceID: localInstanceIDForTestRef(ref),
		Index:              0,
		ExpectedEntryID:    staleEntryID,
	}); err != nil {
		t.Fatalf("turn/cancelQueued of the head: %v", err)
	}
	afterCancel := awaitQueueDepth(ctx, t, client, ref, 1)
	if len(afterCancel.IDs) != 1 {
		t.Fatalf("queue reports depth 1 with %d ids", len(afterCancel.IDs))
	}
	liveEntryID := afterCancel.IDs[0]
	if liveEntryID == staleEntryID {
		t.Fatalf("the cancelled entry %q is still at index 0; the stale-snapshot fixture did not form", staleEntryID)
	}

	gone, err := clientRequest[appwire.TurnPromoteQueuedAsSteerResponse](ctx, client, appwire.MethodTurnPromoteQueuedAsSteer, appwire.TurnPromoteQueuedAsSteerParams{
		Ref:                ref,
		ClientMutationID:   newMutationID(t),
		ExpectedInstanceID: localInstanceIDForTestRef(ref),
		Index:              0,
		ExpectedEntryID:    staleEntryID,
	})
	if err != nil {
		t.Fatalf("turn/promoteQueuedAsSteer of a message that is gone: %v", err)
	}
	if gone.Receipt.TurnID != "" || len(gone.Receipt.ConsumedClientMutationIDs) != 0 {
		t.Fatalf("turn/promoteQueuedAsSteer of %q took %q for turn %q while index 0 holds %q: the wrong message just went to the model",
			staleEntryID, gone.Receipt.ConsumedClientMutationIDs, gone.Receipt.TurnID, liveEntryID)
	}
	if left := awaitQueueDepth(ctx, t, client, ref, 1); left.IDs[0] != liveEntryID {
		t.Fatalf("queue holds %q, want the live entry %q untouched", left.IDs[0], liveEntryID)
	}

	// --- drainAsSteer with the current revision succeeds ----------------------
	drained, err := clientRequest[appwire.TurnDrainAsSteerResponse](ctx, client, appwire.MethodTurnDrainAsSteer, appwire.TurnDrainAsSteerParams{
		Ref:                   ref,
		ClientMutationID:      newMutationID(t),
		ExpectedInstanceID:    localInstanceIDForTestRef(ref),
		ExpectedQueueRevision: afterCancel.Revision,
	})
	if err != nil {
		t.Fatalf("turn/drainAsSteer with current revision %d: %v", afterCancel.Revision, err)
	}
	if !slices.Equal(drained.Receipt.ConsumedClientMutationIDs, []string{second.Receipt.ClientMutationID}) {
		t.Fatalf("turn/drainAsSteer took %q, want the message that still waited, %q", drained.Receipt.ConsumedClientMutationIDs, second.Receipt.ClientMutationID)
	}
	awaitQueueDepth(ctx, t, client, ref, 0)

	round1.RespondToolCall("communicate", communicateArgs("precondition turn done"))
}

// TestE2E_LiveModelStopAndSteerNeedNoTurnID runs the two claims that matter
// most against a real model instead of a scripted one. The scripted provider
// proves the wire and the daemon agree; only a real turn proves the rule holds
// when the thing being stopped is a model streaming tokens back, which is the
// shape of every Stop a user has ever pressed.
//
// Skips by default, and on any machine without credentials: it is extra
// evidence for a rule the fakellm tests already gate, never the gate itself.
func TestE2E_LiveModelStopAndSteerNeedNoTurnID(t *testing.T) {
	e2ecap.RequireLoopbackBind(t)
	e2ecap.RequireProcessInspect(t)
	if testing.Short() {
		t.Skip("live-stack e2e: builds binaries and runs a hub + daemon")
	}
	if os.Getenv("EVENER_LIVE_TESTS") != "1" {
		t.Skip("set EVENER_LIVE_TESTS=1 to run the live-model turn-control e2e test")
	}
	instance := os.Getenv("EVENER_TEST_PROVIDER")
	model := os.Getenv("EVENER_TEST_MODEL")
	if instance == "" || model == "" {
		t.Skip("EVENER_TEST_PROVIDER and EVENER_TEST_MODEL required")
	}
	if os.Getenv("ANTHROPIC_API_KEY") == "" && os.Getenv("OPENAI_API_KEY") == "" {
		t.Skip("no LLM API key in env")
	}

	stack := startHubStackOnProvider(t, fmt.Sprintf(`
default = %q

[providers.%s]
base = %q
`, instance, instance, instance), instance+"/"+model)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	client := stack.dialRPC(ctx, t)

	// A prompt whose answer is long enough that the Stop lands mid-stream. A
	// one-word answer would let the turn end on its own and the test would pass
	// without ever cancelling anything.
	ref := startLiveThread(ctx, t, client, stack,
		"Count from 1 to 400. Print one number per line and nothing else. Do not stop early.")

	running := awaitActiveTurn(ctx, t, client, ref, "")
	// An active turn is published before the model is dispatched, so
	// interrupting here could cancel a turn that never reached the provider --
	// and the test would pass without a live model having done anything. Wait
	// for output the model actually produced.
	awaitModelOutput(ctx, t, client, ref, running)
	t.Logf("live turn in flight with model output: %s", running)

	receipt, err := clientRequest[appwire.TurnInterruptResponse](ctx, client, appwire.MethodTurnInterrupt, appwire.TurnInterruptParams{
		Ref:                ref,
		ClientMutationID:   newMutationID(t),
		ExpectedInstanceID: localInstanceIDForTestRef(ref),
	})
	if err != nil {
		t.Fatalf("turn/interrupt carrying no turn id was refused against live turn %q: %v", running, err)
	}
	if receipt.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("turn/interrupt disposition = %q, want %q", receipt.Receipt.Disposition, appwire.MutationDispositionApplied)
	}
	if receipt.Receipt.TurnID != running {
		t.Fatalf("the receipt names turn %q, but the session was running %q", receipt.Receipt.TurnID, running)
	}
	awaitThread(ctx, t, client, ref, "the live session to stop", func(thread appwire.Thread) bool {
		return thread.Evener.ActiveTurnID == "" && thread.Status.Type != appwire.ThreadStatusActive
	})
	awaitTurnStatus(ctx, t, client, ref, running, "interrupted")

	// And a steer aimed at a turn that is already over lands in the next one.
	const steerText = "EVENER-E2E-LIVE-STEER-TEXT"
	steerReceipt, err := clientRequest[appwire.TurnSteerResponse](ctx, client, appwire.MethodTurnSteer, appwire.TurnSteerParams{
		Ref:                ref,
		ClientMutationID:   newMutationID(t),
		ExpectedInstanceID: localInstanceIDForTestRef(ref),
		Input:              []appwire.InputItem{{Type: "text", Text: "Reply with exactly: " + steerText}},
	})
	if err != nil {
		t.Fatalf("turn/steer after the live turn was stopped: %v", err)
	}
	if steerReceipt.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("turn/steer disposition = %q, want %q", steerReceipt.Receipt.Disposition, appwire.MutationDispositionApplied)
	}
	landedIn := awaitSteeringItem(ctx, t, client, ref, steerText)
	if landedIn == running {
		t.Fatalf("the steer was folded into the stopped turn %q instead of a later one", running)
	}
	// The steering item is written when a turn INCORPORATES the steer, not when
	// the daemon accepts it, so its presence proves the running loop drained the
	// message - and still not that the model read it. The model repeating the
	// marker back is what proves delivery.
	awaitModelEcho(ctx, t, client, ref, steerText)
	t.Logf("live steer landed in turn %s and came back from the model", landedIn)
}

// startLiveThread opens a evener thread on the stack and registers the shutdown
// that keeps the daemon -- a grandchild the hub deliberately outlives -- from
// leaking. t.Cleanup is LIFO, so this runs before startHubStack's hub kill.
func startLiveThread(ctx context.Context, t *testing.T, client *appwire.Client, stack hubStack, opening string) string {
	t.Helper()
	started, err := clientRequest[appwire.ThreadStartResponse](ctx, client, appwire.MethodThreadStart, appwire.ThreadStartParams{
		Harness:         "evener",
		CWD:             stack.workDir,
		Input:           []appwire.InputItem{{Type: "text", Text: opening}},
		Model:           stack.model,
		LaunchOverrides: &appwire.LaunchConfigLayer{Sandbox: "off"},
	})
	if err != nil {
		t.Fatalf("thread/start: %v", err)
	}
	ref := started.Thread.Evener.Ref
	if ref == "" {
		t.Fatalf("thread/start returned no evener ref: %+v", started.Thread)
	}
	t.Cleanup(func() {
		shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancelShutdown()
		// A fresh connection: one open when the session was force-stopped
		// must resume it on a fresh connection before any other action.
		shutdown := stack.dialRPC(shutdownCtx, t)
		if _, err := clientRequest[appwire.EmptyResponse](shutdownCtx, shutdown, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: ref}); err != nil {
			t.Errorf("thread/shutdown left the daemon running: %v", err)
		}
	})
	return ref
}

// awaitQueueDepth waits for the published queue to settle at depth and returns
// the state it settled in, so a test reads the revision and entry ids a real
// client would have read rather than guessing them.
func awaitQueueDepth(ctx context.Context, t *testing.T, client *appwire.Client, ref string, depth int) appwire.QueueState {
	t.Helper()
	var queue appwire.QueueState
	awaitThread(ctx, t, client, ref, "queue depth "+strconv.Itoa(depth), func(thread appwire.Thread) bool {
		if thread.Evener.Queue.Depth != depth {
			return false
		}
		queue = thread.Evener.Queue
		return true
	})
	return queue
}

// awaitTurnStatus waits for the durable transcript to report turnID in the
// given status, and is how "the session actually stopped" is asserted: the
// receipt and the live status projection are both upstream of the record a user
// reads back.
func awaitTurnStatus(ctx context.Context, t *testing.T, client *appwire.Client, ref, turnID, status string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var seen string
	var lastErr error
	for time.Now().Before(deadline) {
		turns, err := readTranscriptTurns(ctx, client, ref, "")
		if err != nil {
			lastErr = err
		} else {
			for _, turn := range turns {
				if turn.ID != turnID {
					continue
				}
				seen = turn.Status
				if turn.Status == status {
					return
				}
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for turn %s to read %q: %v", turnID, status, ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
	t.Fatalf("turn %s never reached status %q in the transcript; last status %q (last poll error: %v)", turnID, status, seen, lastErr)
}

// awaitModelOutput waits for the named turn to carry model-produced output, so
// a caller can act on a turn the provider has demonstrably started rather than
// one that has only been announced.
//
// The budget is generous because the wait is on a real provider: under the load
// of the whole e2e set a live model can take well over a minute to produce, and
// a deadline tuned to an idle machine turns that into a spurious failure. The
// caller's context still bounds the test as a whole.
func awaitModelOutput(ctx context.Context, t *testing.T, client *appwire.Client, ref, turnID string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Minute)
	var lastErr error
	for time.Now().Before(deadline) {
		turns, err := readTranscriptTurns(ctx, client, ref, "full")
		if err != nil {
			lastErr = err
		} else {
			for _, turn := range turns {
				if turn.ID != turnID {
					continue
				}
				for _, item := range turn.Items {
					if item.Type == "agentMessage" && strings.TrimSpace(item.Text) != "" {
						return
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for model output in turn %s: %v", turnID, ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
	t.Fatalf("turn %s produced no model output; anything asserted about it would hold for a turn the provider never ran (last poll error: %v)", turnID, lastErr)
}

// awaitModelEcho waits for text to come back as model output. Unlike a
// steering item -- written when a turn incorporates the steer, via
// consumeSteeringMessage on the drain path -- this can only appear if the
// steer reached the model and the model answered it.
func awaitModelEcho(ctx context.Context, t *testing.T, client *appwire.Client, ref, text string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Minute)
	var lastErr error
	for time.Now().Before(deadline) {
		turns, err := readTranscriptTurns(ctx, client, ref, "full")
		if err != nil {
			lastErr = err
		} else {
			for _, turn := range turns {
				for _, item := range turn.Items {
					if item.Type == "agentMessage" && strings.Contains(item.Text, text) {
						return
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for the model to echo %q: %v", text, ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
	t.Fatalf("%q never came back as model output: the steer was accepted and recorded, but nothing proves the model received it (last poll error: %v)", text, lastErr)
}

// awaitSteeringItem waits for text to appear as a steering item in the durable
// transcript and returns the id of the turn it landed in.
func awaitSteeringItem(ctx context.Context, t *testing.T, client *appwire.Client, ref, text string) string {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		turns, err := readTranscriptTurns(ctx, client, ref, "full")
		if err != nil {
			lastErr = err
		} else {
			for _, turn := range turns {
				for _, item := range turn.Items {
					if item.Type == "steering" && strings.Contains(item.Text, text) {
						return turn.ID
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for %q in the transcript: %v", text, ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
	t.Fatalf("%q never appeared as a steering item in the transcript: the steer was accepted but a user reading the session back never sees it (last poll error: %v)", text, lastErr)
	return ""
}

// readTranscriptTurns starts each observation with the bounded v4 thread/read
// item window. Older transcript items are reached only through the opaque
// cursor returned by that read, so polling does not silently miss a target in
// the history while still avoiding an unbounded initial response.
func readTranscriptTurns(ctx context.Context, client *appwire.Client, ref, itemsView string) ([]appwire.Turn, error) {
	read, err := clientRequest[appwire.ThreadReadResponse](ctx, client, appwire.MethodThreadRead, appwire.ThreadReadParams{
		Ref:          ref,
		IncludeTurns: true,
		ItemsView:    itemsView,
		ItemLimit:    appwire.TranscriptItemPageLimit,
	})
	if err != nil {
		return nil, err
	}
	turns := append([]appwire.Turn(nil), read.Thread.Turns...)
	for cursor := read.OlderCursor; cursor != ""; {
		page, err := clientRequest[appwire.ThreadTurnsListResponse](ctx, client, appwire.MethodThreadTurnsList, appwire.ThreadTurnsListParams{
			Ref:       ref,
			Cursor:    cursor,
			ItemsView: itemsView,
			ItemLimit: appwire.TranscriptItemPageLimit,
		})
		if err != nil {
			return nil, err
		}
		turns = append(turns, page.Data...)
		cursor = page.NextCursor
	}
	return turns, nil
}

// TestE2E_SendPromptToARetiredSession reproduces the reported defect: with the
// session's daemon exited, sending a prompt resumes the session but the prompt
// is never delivered to it.
//
// The assertion is made at the model boundary, the only place that cannot lie:
// if turn/start reached the session, the fake provider receives a request
// carrying the prompt text. A receipt alone proves nothing.
//
// The daemon is retired through the daemon's own retirement authority
// (evener/daemon/retire), which is the same exit an idle retirement produces
// and leaves no recovery fence behind. The prompt is then sent at the two ends
// of that exit: the moment retirement is accepted (the daemon is still alive
// and retiring), and once the roster reports the daemon gone. Fixed sleeps only
// sampled arbitrary offsets into the window -- and sampled them by wall-clock
// timing, so on a slow machine they could miss the state they named -- while
// these two are the deterministic ends of it.
func TestE2E_SendPromptToARetiredSession(t *testing.T) {
	stack, provider := startE2EHubStack(t)

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	client := stack.dialRPC(ctx, t)
	ref := startSessionWithOpeningTurn(ctx, t, client, provider, stack)

	// Each round retires the daemon and then sends a prompt at one of the two
	// deterministic points in the resulting exit: waitGone false is "retirement
	// was just accepted", and true is "the roster reports the daemon gone".
	for round, waitGone := range []bool{false, true} {
		prompt := fmt.Sprintf("EVENER-E2E-RETIRED-PROMPT-%d", round)

		retired := retireDaemonUntilAccepted(ctx, t, client, ref)
		t.Logf("round %d (waitGone=%v): retire accepted=%v phase=%q", round, waitGone, retired.Accepted, retired.Lifecycle.Phase)

		if waitGone {
			// Poll the roster rather than sleep: the send below must land after
			// the exit is complete, and the roster is what says so.
			if err := awaitDaemonGone(ctx, client, ref); err != nil {
				t.Fatalf("round %d: the retired daemon never left the roster", round)
			}
		}

		resp, startErr := clientRequest[appwire.TurnStartResponse](ctx, client, appwire.MethodTurnStart, appwire.TurnStartParams{
			Ref:                ref,
			ClientMutationID:   newMutationID(t),
			ExpectedInstanceID: localInstanceIDForTestRef(ref),
			Input:              []appwire.InputItem{{Type: "text", Text: prompt}},
		})
		t.Logf("round %d (waitGone=%v): turn/start err=%v disposition=%q threadID=%q", round, waitGone, startErr, resp.Receipt.Disposition, resp.Receipt.ThreadID)

		// Decisive: the prompt must reach the model, whether or not the call
		// above reported an error.
		waitCtx, cancelWait := context.WithTimeout(ctx, 60*time.Second)
		next, nextErr := provider.Next(waitCtx.Done())
		cancelWait()
		if nextErr != nil {
			t.Fatalf("round %d (waitGone=%v): the prompt never reached the model (turn/start err=%v): %v", round, waitGone, startErr, nextErr)
		}
		if !next.Contains(prompt) {
			t.Fatalf("round %d (waitGone=%v): the model request does not carry the prompt; messages:\n%s",
				round, waitGone, strings.Join(next.Texts(), "\n"))
		}
		next.RespondToolCall("communicate", communicateArgs("done"))
		awaitThread(ctx, t, client, ref, "the turn to finish", func(thread appwire.Thread) bool {
			return thread.Status.Type != "active"
		})
	}
}

// residentIdentityForRef finds the resident daemon serving ref.
func residentIdentityForRef(list appwire.DaemonListResponse, ref string) (appwire.DaemonIdentity, bool) {
	want := localInstanceIDForTestRef(ref)
	for _, resident := range list.Daemons {
		if resident.Identity.Ref == ref || resident.Identity.Ref == "local:"+want {
			return resident.Identity, true
		}
	}
	return appwire.DaemonIdentity{}, false
}

// TestE2E_SendPromptAfterDaemonDiedMidTurn is the reported flow, in the state a
// daemon that dies while a turn is in flight leaves behind: a durable pending
// turn/start whose turn never finished.
//
// The claim under test is that the caller's NEW prompt runs once the session is
// resumed. The resumed session keeps the dead turn's claim (the durable
// snapshot names an ActiveTurnID, and that turn's own pending start owns it, so
// load deliberately preserves it), and that must not cost the caller the
// prompt.
//
// The assertion is made in two steps at the model boundary, the only place that
// cannot lie, and it pins ORDER as well as delivery: the recovered prompt must
// reach the model first and the user's new prompt after it. The recovered
// turn's id was reserved before the crash, so it is the older of the two, and
// the new prompt was admitted behind it.
func TestE2E_SendPromptAfterDaemonDiedMidTurn(t *testing.T) {
	stack, provider := startE2EHubStack(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	client := stack.dialRPC(ctx, t)

	const (
		deadPrompt = "EVENER-E2E-MIDTURN-DEAD"
		newPrompt  = "EVENER-E2E-MIDTURN-NEW"
	)

	ref := startLiveThread(ctx, t, client, stack, deadPrompt)

	// Round 1 arrives and is deliberately left unanswered: the turn is in
	// flight when the daemon dies.
	round1, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatalf("waiting for the first model request: %v", err)
	}
	if !round1.Contains(deadPrompt) {
		t.Fatalf("the first model request does not carry the opening prompt; messages:\n%s", strings.Join(round1.Texts(), "\n"))
	}

	identity := residentDaemonIdentity(ctx, t, client, ref)
	// SIGKILL, not a force stop: this is the ungraceful exit whose durable
	// state (an active-turn claim, a pending start) the restore has to
	// reconcile, and it leaves no recovery obligation behind.
	t.Logf("killing daemon pid=%d mid-turn", identity.PID)
	if err := daemonRetirementKillPID(identity.PID); err != nil {
		t.Fatalf("kill daemon pid %d: %v", identity.PID, err)
	}
	// Wait for the roster to drop the killed daemon: the send below is only the
	// reported flow once the hub reads this session as exited.
	if err := awaitDaemonGone(ctx, client, ref); err != nil {
		t.Fatal("the killed daemon never left the roster")
	}

	// The user's next prompt. This is the send the report is about.
	resp, startErr := clientRequest[appwire.TurnStartResponse](ctx, client, appwire.MethodTurnStart, appwire.TurnStartParams{
		Ref:                ref,
		ClientMutationID:   newMutationID(t),
		ExpectedInstanceID: localInstanceIDForTestRef(ref),
		Input:              []appwire.InputItem{{Type: "text", Text: newPrompt}},
	})
	t.Logf("turn/start after the mid-turn kill: err=%v disposition=%q", startErr, resp.Receipt.Disposition)

	// Ordering is the claim under test, not merely delivery. The resumed
	// session's first model request must be the recovered (dead) prompt: that
	// turn was reserved first -- its id has the lower sequence, minted before
	// the crash -- and the user's new prompt was admitted behind it. A resume
	// that runs them in the other order executes the user's latest words against
	// the dead turn's state and leaves the stale prompt trailing after them,
	// which is not what was promised.
	//
	// The assertion is on the NEWEST user message of each request, not
	// Call.Contains. Contains searches the whole conversation, so the dead
	// prompt replayed from round one satisfies it even when this round ran the
	// new prompt. The newest user message is the one that names what the round
	// actually ran, so the recovered prompt must be it and the new prompt, which
	// has not run yet, must not be.
	recoveredWaitCtx, cancelRecoveredWait := context.WithTimeout(ctx, 60*time.Second)
	defer cancelRecoveredWait()
	recovered, recoveredErr := provider.Next(recoveredWaitCtx.Done())
	if recoveredErr != nil {
		t.Fatalf("the recovered turn never reached the model (turn/start err=%v): %v", startErr, recoveredErr)
	}
	recoveredNewestUser := newestUserText(recovered)
	t.Logf("model request 1 newest user message carries dead=%v new=%v",
		strings.Contains(recoveredNewestUser, deadPrompt), strings.Contains(recoveredNewestUser, newPrompt))
	if !strings.Contains(recoveredNewestUser, deadPrompt) || strings.Contains(recoveredNewestUser, newPrompt) {
		t.Fatalf("the resumed session ran the new prompt BEFORE the recovered one; newest user message=%q turn/start err=%v messages:\n%s",
			recoveredNewestUser, startErr, strings.Join(recovered.Texts(), "\n"))
	}
	recovered.RespondToolCall("communicate", communicateArgs("recovered turn done"))

	// Only then does the prompt the user sent run. There is deliberately no wait
	// for the thread to fall idle here: the follow-up it was admitted behind is
	// already the next active turn and is sitting at its own model request, so
	// waiting for an idle thread would wait for a request this test is the one
	// that must answer. Its newest user message must be the new prompt, with no
	// dead prompt trailing it. This wait gets a FRESH budget: sharing one
	// deadline with the recovered turn's wait would let time spent there eat
	// this one's and flake the test on a slow host.
	nextWaitCtx, cancelNextWait := context.WithTimeout(ctx, 60*time.Second)
	defer cancelNextWait()
	next, nextErr := provider.Next(nextWaitCtx.Done())
	if nextErr != nil {
		t.Fatalf("the new prompt never reached the model after the recovered turn (turn/start err=%v): %v", startErr, nextErr)
	}
	nextNewestUser := newestUserText(next)
	t.Logf("model request 2 newest user message carries dead=%v new=%v",
		strings.Contains(nextNewestUser, deadPrompt), strings.Contains(nextNewestUser, newPrompt))
	if !strings.Contains(nextNewestUser, newPrompt) || strings.Contains(nextNewestUser, deadPrompt) {
		t.Fatalf("the model request after the recovered turn is not the new prompt; newest user message=%q turn/start err=%v messages:\n%s",
			nextNewestUser, startErr, strings.Join(next.Texts(), "\n"))
	}
}

// newestUserText returns the text of the last user-role message in a model
// request -- the prompt the round is answering. Call.Contains searches the whole
// conversation, so a prompt replayed from an earlier round satisfies it even
// when the round under test ran a different prompt; the newest user message is
// the one that names what this round actually ran.
func newestUserText(call *fakellm.Call) string {
	lines := call.Texts()
	for _, line := range slices.Backward(lines) {
		if text, ok := strings.CutPrefix(line, "user: "); ok {
			return text
		}
	}
	return ""
}

// TestE2E_RetireOverlappedByAnotherOwnershipAction pins the contract #4052
// gives the hub: it holds none of a session's alias locks while a retire it
// forwarded waits in the daemon (on a held session namer, #3921), so a
// resume, force stop or deletion can overlap that retire. Each ends in a
// consistent state, a stopped or re-resumed daemon and never one left
// half-claimed: the session resumes afterwards, resident. It pins those end
// states; that the overlapping action no longer waits on the retire is pinned
// deterministically by TestDaemonRetireInFlightHoldsNoSessionLock.
func TestE2E_RetireOverlappedByAnotherOwnershipAction(t *testing.T) {
	e2ecap.RequireLoopbackBind(t)
	e2ecap.RequireProcessInspect(t)
	if testing.Short() {
		t.Skip("live-stack e2e: builds binaries and runs a hub + daemon")
	}
	// The archive overlap is not here: its retire outcome turns on whether the
	// retire's hub-side check (archivedRetireRefusal) or the archive's decision
	// wins the session's alias lock, and two connections cannot order that.
	// TestDaemonRetireCheckedBeforeAnOverlappingArchive pins it deterministically
	// by gating the daemon's answer, so the retire is provably past its check.
	var cases []concurrentCase
	for _, overlap := range []string{"force stop", "delete", "resume"} {
		cases = append(cases, concurrentCase{name: overlap, run: func(t *testing.T) {
			provider, err := fakellm.New()
			if err != nil {
				t.Fatalf("start fake provider: %v", err)
			}
			t.Cleanup(func() {
				provider.Close()
			})
			stack := startHubStack(t, provider)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			client := stack.dialRPC(ctx, t)
			releaseNamer := provider.HoldNamer()
			defer releaseNamer()
			ref := startSessionWithOpeningTurn(ctx, t, client, provider, stack)

			identity := residentDaemonIdentity(ctx, t, client, ref)
			// The client's request-id observer fires when the retire request is
			// minted, before its frame is sent, so the retire is issued before
			// the probe below.
			issued := make(chan struct{})
			retired := make(chan overlappedRetire, 1)
			go func() {
				retireCtx := appwire.WithRequestIDObserver(ctx, func(appwire.ID) { close(issued) })
				resp, err := clientRequest[appwire.DaemonRetireResponse](retireCtx, client, appwire.MethodEvenerDaemonRetire, appwire.DaemonRetireParams{Identity: identity})
				retired <- overlappedRetire{resp, err}
			}()
			awaitRetireInProgress(ctx, t, client, ref, issued, retired)
			// The overlapping action comes from its own connection, as a
			// second client's would, so this pins an overlap between two
			// connections rather than a queue on one.
			other := stack.dialRPC(ctx, t)
			// Well inside the namer's 15s hold, so an action that waited
			// behind the retire fails rather than racing its answer.
			actionCtx, cancelAction := context.WithTimeout(ctx, 8*time.Second)
			defer cancelAction()

			switch overlap {
			case "force stop":
				_, err = clientRequest[appwire.EmptyResponse](actionCtx, other, appwire.MethodEvenerThreadForceStop, appwire.ThreadForceStopParams{Ref: ref})
			case "delete":
				var deleted appwire.SessionDeleteResponse
				deleted, err = clientRequest[appwire.SessionDeleteResponse](actionCtx, other, appwire.MethodEvenerSessionDelete, appwire.SessionDeleteParams{Ref: ref})
				if err == nil && len(deleted.Deleted) != 0 {
					t.Fatalf("delete during the retire deleted %v, want the live session skipped", deleted.Deleted)
				}
			case "resume":
				_, err = clientRequest[appwire.ThreadResumeResponse](actionCtx, other, appwire.MethodThreadResume, appwire.ThreadResumeParams{Ref: ref})
			}
			if err != nil {
				t.Fatalf("%s during the retire: %v", overlap, err)
			}
			if overlap == "force stop" {
				releaseNamer()
				// The stop cancels the forwarded retire before ending the daemon.
				if got := <-retired; got.err == nil {
					t.Fatalf("retire overlapped by a force stop = accepted=%t, want its forward cancelled", got.resp.Accepted)
				}
			} else {
				assertRetireStillPending(t, retired)
				releaseNamer()
				if got := <-retired; got.err != nil || !got.resp.Accepted {
					t.Fatalf("retire overlapped by a %s = accepted=%t %v, want accepted once the namer settled", overlap, got.resp.Accepted, got.err)
				}
			}
			if err := awaitDaemonGone(ctx, client, ref); err != nil {
				t.Fatalf("the daemon is still resident after the %s and the retire: %v", overlap, err)
			}
			// Nothing was left half-claimed: the session resumes, resident. A
			// force-stopped session takes its explicit Resume on a fresh
			// connection, as that contract requires.
			resumer := client
			if overlap == "force stop" {
				resumer = stack.dialRPC(ctx, t)
			}
			if _, err := clientRequest[appwire.ThreadResumeResponse](ctx, resumer, appwire.MethodThreadResume, appwire.ThreadResumeParams{Ref: ref}); err != nil {
				t.Fatalf("resume after the %s and the retire: %v", overlap, err)
			}
			list, err := clientRequest[appwire.DaemonListResponse](ctx, client, appwire.MethodEvenerDaemonList, appwire.DaemonListParams{})
			if err != nil {
				t.Fatalf("evener/daemon/list: %v", err)
			}
			for _, row := range list.Daemons {
				if row.Identity.Ref != ref {
					continue
				}
				if row.Lifecycle != nil && row.Lifecycle.Phase != "resident" {
					t.Fatalf("the re-resumed daemon is in phase %q, want resident", row.Lifecycle.Phase)
				}
				// The archive overlapping the retire persisted its decision.
				if row.Archived != (overlap == "archive") {
					t.Fatalf("the re-resumed daemon's row archived=%t after the %s", row.Archived, overlap)
				}
			}
			if _, found := residentIdentityForRef(list, ref); !found {
				t.Fatalf("no resident daemon for %s after the resume: %+v", ref, list.Daemons)
			}
		}})
	}
	runCasesConcurrently(t, cases)
}

type overlappedRetire struct {
	resp appwire.DaemonRetireResponse
	err  error
}

// assertRetireStillPending requires the retire to be unanswered after the
// overlapping action returned: the daemon holds it while the session namer is
// held, and it was already in progress (awaitRetireInProgress).
func assertRetireStillPending(t *testing.T, retired <-chan overlappedRetire) {
	t.Helper()
	select {
	case got := <-retired:
		t.Fatalf("the retire answered (accepted=%t, %v) before the overlapping action returned, so the action waited on it", got.resp.Accepted, got.err)
	default:
	}
}

// awaitRetireInProgress returns once the retire issued on client is being
// served and a later thread/read on that same connection is answered while the
// retire is still unanswered. The retire now runs off the connection's serial
// worker (#4080), so it no longer parks the connection: the old probe — a
// thread/read that times out behind it — relied on the stall #4080 removes.
// issued is closed by the client's request-id observer when the retire request
// is minted, before its frame is sent, so the retire was issued before the
// read; the read's own answer is what this checks, never the write order. That
// the retire also reached the daemon is pinned deterministically, not here:
// TestDaemonRetireInFlightHoldsNoSessionLock and
// TestDaemonRetireDoesNotHoldALaterRequestOnItsConnection gate the daemon's own
// answer and read the state while it is held. The namer stays held here, so
// the retire cannot be accepted before this test releases it. It fails if the
// retire answers first.
func awaitRetireInProgress(ctx context.Context, t *testing.T, client *appwire.Client, ref string, issued <-chan struct{}, retired <-chan overlappedRetire) {
	t.Helper()
	select {
	case <-issued:
	case got := <-retired:
		t.Fatalf("the retire answered (accepted=%t, %v) before it was issued", got.resp.Accepted, got.err)
	case <-time.After(5 * time.Second):
		t.Fatal("the retire was never issued on the connection")
	}
	// A read on the retire's connection must be answered while the retire
	// waits; only a request parked behind the retire times out.
	deadline := time.Now().Add(30 * time.Second)
	for {
		probe, cancel := context.WithTimeout(ctx, time.Second)
		_, err := clientRequest[appwire.ThreadReadResponse](probe, client, appwire.MethodThreadRead, appwire.ThreadReadParams{Ref: ref})
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			break // answered, by the daemon or by a refusal
		}
		if time.Now().After(deadline) {
			t.Fatal("a thread/read on the retire's connection was never served while the retire waited (#4080)")
		}
	}
	select {
	case got := <-retired:
		t.Fatalf("the retire answered (accepted=%t, %v) before anything could overlap it", got.resp.Accepted, got.err)
	default:
	}
}

// subscribeThreadNotifications drains the client's notification stream into a
// model-changed channel and a recovery-resync signal. There is one pump per
// client on purpose: notifications arrive on a single channel, so a second
// pump would take a random subset of the stream.
func subscribeThreadNotifications(client *appwire.Client) (<-chan appwire.ThreadModelChangedParams, <-chan struct{}) {
	modelChanged := make(chan appwire.ThreadModelChangedParams, 8)
	resynced := make(chan struct{}, 4)
	go func() {
		for notification := range client.Notifications() {
			switch notification.Method {
			case appwire.NotifyThreadModelChanged:
				var params appwire.ThreadModelChangedParams
				if json.Unmarshal(notification.Params, &params) != nil {
					continue
				}
				modelChanged <- params
			case appwire.NotifyEvenerThreadResync:
				select {
				case resynced <- struct{}{}:
				default:
				}
			}
		}
	}()
	return modelChanged, resynced
}

// awaitModelChanged returns the first model-changed frame carrying wantModel,
// skipping frames for other models, since a test may switch more than once.
func awaitModelChanged(ctx context.Context, t *testing.T, ch <-chan appwire.ThreadModelChangedParams, wantModel string) appwire.ThreadModelChangedParams {
	t.Helper()
	for {
		select {
		case params := <-ch:
			if params.Model == wantModel {
				return params
			}
		case <-time.After(45 * time.Second):
			t.Fatalf("no thread/model/changed with model %q reached the hub subscriber", wantModel)
		case <-ctx.Done():
			t.Fatalf("waiting for thread/model/changed with model %q: %v", wantModel, ctx.Err())
		}
	}
}

// TestE2E_ModelSwitchOnColdSessionReachesTheResumedSubscriber pins the
// at-rest pick for the shape the live-stack tests cannot reach from a live
// daemon: a session whose daemon has exited. The hub folds the pick into the
// resume it launches behind thread/model/set (app_model.go's
// setThreadModelWithResume), so the session comes up already on the picked
// model — an unlisted pick refuses the whole set before any child starts and
// the session stays down — and the pane that subscribed while the session was
// cold must learn the switch the same way - through the re-established relay -
// so the label converges without a re-read. A frame lost across the resume cut
// reads to the user as the switch silently flipping back to the old model.
func TestE2E_ModelSwitchOnColdSessionReachesTheResumedSubscriber(t *testing.T) {
	stack, provider := startE2EHubStack(t)
	provider.AdvertiseModels(fakellm.ModelID, fakellm.SwitchTargetID)

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	client := stack.dialRPC(ctx, t)

	const openingPrompt = "EVENER-E2E-COLD-SWITCH-OPENING"

	started, err := clientRequest[appwire.ThreadStartResponse](ctx, client, appwire.MethodThreadStart, appwire.ThreadStartParams{
		Harness:         "evener",
		CWD:             stack.workDir,
		Input:           []appwire.InputItem{{Type: "text", Text: openingPrompt}},
		Model:           stack.model,
		LaunchOverrides: &appwire.LaunchConfigLayer{Sandbox: "off"},
	})
	if err != nil {
		t.Fatalf("thread/start: %v", err)
	}
	ref := started.Thread.Evener.Ref
	if ref == "" {
		t.Fatalf("thread/start returned no evener ref: %+v", started.Thread)
	}
	t.Cleanup(func() {
		shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancelShutdown()
		_, _ = clientRequest[appwire.EmptyResponse](shutdownCtx, client, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: ref})
	})

	// One real turn, so the session has a settled turn and its meta on disk.
	round1, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatalf("waiting for the opening model request: %v", err)
	}
	if !round1.Contains(openingPrompt) {
		t.Fatalf("the opening prompt never reached the model")
	}
	round1.RespondToolCall("communicate", communicateArgs("opening turn done"))
	awaitThread(ctx, t, client, ref, "the opening turn to finish", func(thread appwire.Thread) bool {
		return thread.Status.Type != "active"
	})

	// Retire the daemon and wait until the roster no longer lists it: the
	// session below is picked in the cold, exited state, exactly the shape
	// the dashboard shows after a daemon exits.
	retireDaemonUntilAccepted(ctx, t, client, ref)
	if err := awaitDaemonGone(ctx, client, ref); err != nil {
		t.Fatal("the retired daemon never left the roster")
	}

	// The pane subscribes while the session is cold, the way the session pane
	// is open on an exited session.
	// An invalid model refuses the whole set before any child starts: the
	// session stays down instead of coming up on its old model.
	if _, err := clientRequest[appwire.EmptyResponse](ctx, client, appwire.MethodThreadModelSet, appwire.ThreadModelSetParams{
		Ref:           ref,
		ModelProvider: "fake",
		Model:         "no-such-model",
	}); err == nil {
		t.Fatal("model/set with an unlisted model on the cold session succeeded, want the whole set refused")
	}
	coldRead, err := clientRequest[appwire.ThreadReadResponse](ctx, client, appwire.MethodThreadRead, appwire.ThreadReadParams{Ref: ref})
	if err != nil {
		t.Fatalf("thread/read after the refused pick: %v", err)
	}
	if coldRead.Thread.Status.Type != appwire.ThreadStatusNotLoaded {
		t.Fatalf("after the refused pick the session is %q, want it still down", coldRead.Thread.Status.Type)
	}

	if _, err := clientRequest[appwire.ThreadReadResponse](ctx, client, appwire.MethodThreadRead, appwire.ThreadReadParams{Ref: ref, Subscribe: true}); err != nil {
		t.Fatalf("thread/read subscribe on the cold session: %v", err)
	}
	modelChanged, resynced := subscribeThreadNotifications(client)

	if _, err := clientRequest[appwire.EmptyResponse](ctx, client, appwire.MethodThreadModelSet, appwire.ThreadModelSetParams{
		Ref:           ref,
		ModelProvider: "fake",
		Model:         fakellm.SwitchTargetID,
	}); err != nil {
		t.Fatalf("thread/model/set on the cold session: %v", err)
	}

	// A pick on a cold session resumes the daemon behind the set, and the
	// switch's frame can be emitted before the hub's relay has re-attached to
	// the resumed daemon. The subscriber must still converge: either the
	// frame itself arrives, or the relay's recovery resync does, which is the
	// signal a pane re-reads on. Either way the thread's authoritative state
	// must show the switch.
	select {
	case params := <-modelChanged:
		if params.Model != fakellm.SwitchTargetID || params.ModelProvider != "fake" {
			t.Fatalf("thread/model/changed = provider %q model %q, want fake/%s", params.ModelProvider, params.Model, fakellm.SwitchTargetID)
		}
	case <-resynced:
	case <-time.After(45 * time.Second):
		t.Fatal("neither thread/model/changed nor a recovery resync reached the subscriber that attached while the session was cold")
	case <-ctx.Done():
		t.Fatalf("waiting for the cold-session switch to reach the subscriber: %v", ctx.Err())
	}

	read, err := clientRequest[appwire.ThreadReadResponse](ctx, client, appwire.MethodThreadRead, appwire.ThreadReadParams{Ref: ref})
	if err != nil {
		t.Fatalf("thread/read after the cold-session switch: %v", err)
	}
	if read.Thread.ModelProvider != fakellm.SwitchTargetID {
		t.Fatalf("thread/read ModelProvider after the cold-session switch = %q, want %q", read.Thread.ModelProvider, fakellm.SwitchTargetID)
	}
	if !read.Thread.Evener.SupportsReasoning {
		t.Fatal("thread/read after the cold-session switch lost the picked model's reasoning profile: SupportsReasoning=false, want the footer's effort-control verdict")
	}
}

// TestE2E_ModelSwitchQueuesMidTurnAndPushesAtRest drives the composer's model
// contract against the real hub and the real daemon it spawns: a model picked
// while a turn is running is accepted and applied at the turn boundary (so the
// message the user was typing runs on the new model, and the running turn
// finishes on the one it started with), and a pick made at rest pushes
// thread/model/changed to the subscribed web client and shows in thread/read.
//
// The old behavior this replaces refused the mid-turn pick with Conflict
// "session is processing" — the exact error a composer user saw — leaving no
// way to choose the next turn's model while the current one ran.
func TestE2E_ModelSwitchQueuesMidTurnAndPushesAtRest(t *testing.T) {
	stack, provider := startE2EHubStack(t)
	provider.AdvertiseModels(fakellm.ModelID, fakellm.SwitchTargetID)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	client := stack.dialRPC(ctx, t)

	const (
		openingPrompt = "EVENER-E2E-MODEL-SWITCH-OPENING"
		queuedText    = "EVENER-E2E-MODEL-SWITCH-QUEUED"
	)

	started, err := clientRequest[appwire.ThreadStartResponse](ctx, client, appwire.MethodThreadStart, appwire.ThreadStartParams{
		Harness:         "evener",
		CWD:             stack.workDir,
		Input:           []appwire.InputItem{{Type: "text", Text: openingPrompt}},
		Model:           stack.model,
		LaunchOverrides: &appwire.LaunchConfigLayer{Sandbox: "off"},
	})
	if err != nil {
		t.Fatalf("thread/start: %v", err)
	}
	ref := started.Thread.Evener.Ref
	if ref == "" {
		t.Fatalf("thread/start returned no evener ref: %+v", started.Thread)
	}
	t.Cleanup(func() {
		shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancelShutdown()
		if _, err := clientRequest[appwire.EmptyResponse](shutdownCtx, client, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: ref}); err != nil {
			t.Errorf("thread/shutdown left the daemon running: %v", err)
		}
	})

	if _, err := clientRequest[appwire.ThreadReadResponse](ctx, client, appwire.MethodThreadRead, appwire.ThreadReadParams{Ref: ref, Subscribe: true}); err != nil {
		t.Fatalf("thread/read subscribe: %v", err)
	}
	modelChanged, _ := subscribeThreadNotifications(client)

	// Round 1 held open: the turn is genuinely in flight while the pick fires.
	round1, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatalf("waiting for the session's first model request: %v", err)
	}

	// The mid-turn pick. This used to answer Conflict "session is processing"
	// through the hub; it must now be accepted and queued for the boundary.
	if _, err := clientRequest[appwire.EmptyResponse](ctx, client, appwire.MethodThreadModelSet, appwire.ThreadModelSetParams{
		Ref:           ref,
		ModelProvider: "fake",
		Model:         fakellm.SwitchTargetID,
	}); err != nil {
		t.Fatalf("mid-turn thread/model/set: %v", err)
	}

	// The composer's send-while-busy: the typed message queues behind the turn.
	queueReceipt, err := clientRequest[appwire.TurnQueueResponse](ctx, client, appwire.MethodTurnQueue, appwire.TurnQueueParams{
		Ref:                ref,
		ClientMutationID:   newMutationID(t),
		ExpectedInstanceID: localInstanceIDForTestRef(ref),
		Input:              []appwire.InputItem{{Type: "text", Text: queuedText}},
	})
	if err != nil {
		t.Fatalf("turn/queue behind the in-flight turn: %v", err)
	}
	if queueReceipt.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("turn/queue disposition = %q, want %q", queueReceipt.Receipt.Disposition, appwire.MutationDispositionApplied)
	}

	// End the first turn. It finishes on the model it started with.
	if got, _ := round1.Body["model"].(string); got != fakellm.ModelID {
		t.Fatalf("first turn ran on model %q, want the launch model %q", got, fakellm.ModelID)
	}
	round1.RespondToolCall("communicate", communicateArgs("first turn done"))

	// The queued message's turn opens with the SWITCHED model in its first
	// request: the boundary applied the pick before this turn began.
	round2, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatalf("waiting for the queued message's model request: %v", err)
	}
	if got, _ := round2.Body["model"].(string); got != fakellm.SwitchTargetID {
		t.Fatalf("queued turn ran on model %q, want the queued switch %q", got, fakellm.SwitchTargetID)
	}
	if !round2.Contains(queuedText) {
		t.Fatalf("the queued message never reached the session: no turn carried %q", queuedText)
	}

	// The boundary-applied switch reaches the subscribed web client through
	// the hub, so every surface's label converges without a re-read.
	params := awaitModelChanged(ctx, t, modelChanged, fakellm.SwitchTargetID)
	if params.ModelProvider != "fake" {
		t.Fatalf("thread/model/changed ModelProvider = %q, want %q", params.ModelProvider, "fake")
	}

	round2.RespondToolCall("communicate", communicateArgs("second turn done"))

	// AT REST: a further pick applies immediately and pushes the same way.
	if _, err := clientRequest[appwire.EmptyResponse](ctx, client, appwire.MethodThreadModelSet, appwire.ThreadModelSetParams{
		Ref:           ref,
		ModelProvider: "fake",
		Model:         fakellm.ModelID,
	}); err != nil {
		t.Fatalf("at-rest thread/model/set: %v", err)
	}
	if params := awaitModelChanged(ctx, t, modelChanged, fakellm.ModelID); params.ModelProvider != "fake" {
		t.Fatalf("at-rest thread/model/changed ModelProvider = %q, want %q", params.ModelProvider, "fake")
	}
	read, err := clientRequest[appwire.ThreadReadResponse](ctx, client, appwire.MethodThreadRead, appwire.ThreadReadParams{Ref: ref})
	if err != nil {
		t.Fatalf("thread/read after the at-rest switch: %v", err)
	}
	if read.Thread.ModelProvider != fakellm.ModelID {
		t.Fatalf("thread/read ModelProvider after the at-rest switch = %q, want %q", read.Thread.ModelProvider, fakellm.ModelID)
	}
}

// TestE2E_HubRefreshesTheCatalogUnlessOffline covers the one thing the rest of
// the suite turns off: a hub as users run it asks for the model catalog, and
// comes up although the request is refused.
func TestE2E_HubRefreshesTheCatalogUnlessOffline(t *testing.T) {
	e2ecap.RequireLoopbackBind(t)
	e2ecap.RequireProcessInspect(t)
	if testing.Short() {
		t.Skip("live-stack e2e: builds binaries and runs a hub")
	}
	upstream, err := url.Parse(registry.UpstreamURL)
	if err != nil {
		t.Fatal(err)
	}
	outside := startOutsideProxy(t)
	bin := filepath.Join(liveStackBinaries(t, repoRootForTestMain()), "evener")
	// Users leave the variable unset, which must not mean offline.
	online := slices.DeleteFunc(os.Environ(), func(entry string) bool {
		return strings.HasPrefix(entry, envvars.EVENEROffline.Name+"=")
	})
	startHubStackWithOptions(t, "", "", bin, hubStackOptions{
		ChildEnv: append(online, "HOME="+t.TempDir()),
		Outside:  outside,
	})
	testwait.Until(t, "the hub to ask for the model catalog", func() bool {
		return slices.Contains(outside.asked(), upstream.Host+":443")
	})
}

// TestE2E_StartingASessionThatHasDaemonStartupContext is the whole path a user
// takes when they start a session, against a daemon that injects context of its
// own before the user has said anything.
//
// A SessionStart hook is the deterministic way to produce that state: its stdout
// becomes model context, which the session queues as daemon-authored steering
// during startup. Sessions in the rest of this suite run in bare temp dirs with
// no hooks, so their steering queue is empty at boot and none of them can see
// this.
//
// What must hold: nothing runs a turn to carry that context. thread/start
// issues turn/start for the opening prompt right after the spawn
// (app_threadlifecycle.go), so a turn started for the daemon's own context can
// hold the session's turn identity and keep that prompt waiting. The context still has to reach the model, riding the
// user's first turn the way steering is meant to.
func TestE2E_StartingASessionThatHasDaemonStartupContext(t *testing.T) {
	stack, provider := startE2EHubStack(t)

	const contextMarker = "EVENER-E2E-DAEMON-STARTUP-CONTEXT"
	pluginDir := writeSessionStartContextPlugin(t, contextMarker)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	client := stack.dialRPC(ctx, t)

	const openingPrompt = "EVENER-E2E-OPENING-PROMPT"
	started, err := clientRequest[appwire.ThreadStartResponse](ctx, client, appwire.MethodThreadStart, appwire.ThreadStartParams{
		Harness:         "evener",
		CWD:             stack.workDir,
		Input:           []appwire.InputItem{{Type: "text", Text: openingPrompt}},
		Model:           stack.model,
		LaunchOverrides: &appwire.LaunchConfigLayer{Sandbox: "off", PluginDirs: []string{pluginDir}},
	})
	if err != nil {
		t.Fatalf("thread/start against a daemon with startup context: %v", err)
	}
	ref := started.Thread.Evener.Ref
	if ref == "" {
		t.Fatalf("thread/start returned no ref: %#v", started.Thread)
	}
	t.Cleanup(func() {
		_, _ = clientRequest[appwire.EmptyResponse](context.Background(), client, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: ref})
	})
	// The opening turn is the user's, and it is the FIRST turn: a turn started
	// for the daemon's own context would have taken this id.
	if started.Turn.ID == "" {
		t.Fatal("thread/start returned no opening turn; the user's prompt did not get one")
	}

	// The user's prompt reaches the model, and the daemon's startup context
	// rides along with it rather than having had a turn of its own.
	call, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatalf("the opening prompt never reached the model: %v", err)
	}
	body, marshalErr := json.Marshal(call.Body)
	if marshalErr != nil {
		t.Fatalf("marshal the model request: %v", marshalErr)
	}
	request := string(body)
	if !containsAll(request, openingPrompt, contextMarker) {
		t.Fatalf("the first model request is missing the prompt or the startup context: %s", request)
	}
	call.RespondText("acknowledged")
}

// writeSessionStartContextPlugin installs a plugin whose SessionStart hook
// prints marker on stdout. A context event's plain stdout becomes model
// context, which the session queues as daemon-authored steering while it starts.
func writeSessionStartContextPlugin(t *testing.T, marker string) string {
	t.Helper()
	dir := t.TempDir()
	manifestDir := filepath.Join(dir, ".claude-plugin")
	if err := os.MkdirAll(manifestDir, 0o755); err != nil {
		t.Fatalf("create plugin manifest dir: %v", err)
	}
	manifest := map[string]any{
		"name":        "e2e-startup-context",
		"version":     "0.0.1",
		"description": "emits model context at session start",
		"hooks": map[string]any{
			"SessionStart": []any{
				map[string]any{
					"matcher": "*",
					"hooks": []any{
						map[string]any{
							"type":    "command",
							"command": "printf '%s' " + marker,
							"timeout": 10,
						},
					},
				},
			},
		},
	}
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		t.Fatalf("marshal plugin manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(manifestDir, "plugin.json"), data, 0o644); err != nil {
		t.Fatalf("write plugin manifest: %v", err)
	}
	return dir
}

func containsAll(haystack string, needles ...string) bool {
	for _, needle := range needles {
		if !strings.Contains(haystack, needle) {
			return false
		}
	}
	return true
}
