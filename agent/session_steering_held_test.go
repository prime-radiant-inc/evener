package agent

import (
	"context"
	"errors"
	"os"
	"slices"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// TestStopParksPendingUserSteering is the #174 rail: a Stop that lands at a
// turn boundary is Applied, and without the SteeringHeld gate the still-OPEN
// steering rail restarts the session and delivers the steer to the model
// anyway. The steer must stay parked -- no model round, no restart -- until the
// user asks for something to run.
//
// The steer stays in PendingExecutions/SteeringOrder where it already durably
// lives, so its causal provenance is never at risk (issue #146, Option C —
// park in place). Delivery stays a steering injection, not a converted new
// instruction.
func TestStopParksPendingUserSteering(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()
	serveSession(t, sess)

	// A turn is running, the user steers it, and the steer has not been injected
	// yet -- injection happens at a round boundary, so this is the state during
	// any long tool call.
	turnID := runningStartTurn(t, sess, "running-turn", "do the thing")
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
	if cancels != 1 {
		t.Fatalf("Stop cancelled %d times, want exactly 1", cancels)
	}
	if response.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("Stop disposition = %q, want %q", response.Receipt.Disposition, appwire.MutationDispositionApplied)
	}
	if response.Receipt.TurnID != turnID {
		t.Fatalf("Stop receipt turn = %q, want the running turn %q", response.Receipt.TurnID, turnID)
	}

	// The gate is set: the steer is parked behind SteeringHeld.
	if !sess.clientMutations.Committed().SteeringHeld {
		t.Fatal("Stop did not set SteeringHeld; the steering rail is still open and the steer will be delivered anyway")
	}

	// The pending-user-input wake is what would restart the session to deliver
	// the steer. Install it AFTER the Stop so the count reflects only post-Stop
	// wakes: at install time the steer is pending and the gate is set, so a
	// wake that respects the gate fires zero times here.
	var mu sync.Mutex
	wakes := 0
	sess.SetPendingUserInputWakeFunc(func() {
		mu.Lock()
		wakes++
		mu.Unlock()
	})

	// The steer is still durably pending -- it never moved storage, so its
	// causal provenance is intact (issue #146).
	if !sess.hasPendingUserSteering() {
		t.Fatal("the Stop consumed the user's steering: they typed it, it never reached the model, and it is gone")
	}
	snapshot := sess.clientMutations.Snapshot()
	if pending, ok := snapshot.PendingExecutions["steer-mid-round"]; !ok || pending.ExecutionState != "accepted" {
		t.Fatalf("the parked steer is not still accepted in PendingExecutions: %#v", snapshot.PendingExecutions)
	}

	// wakeForPendingSteering must NOT fire while held: a fire here would restart
	// the session and deliver the steer to the model anyway -- the open
	// steering rail this gate exists to close.
	sess.wakeForPendingSteering()
	mu.Lock()
	if wakes != 0 {
		t.Fatalf("wakeForPendingSteering fired %d time(s) while SteeringHeld is set; the parked steer restarts the session", wakes)
	}
	mu.Unlock()

	// claimSteeringCarrierTurn must refuse to claim while held: claiming would
	// hand the steer to a turn the Stop just ended.
	if claimedID, ok := sess.claimSteeringCarrierTurn(); ok {
		t.Fatalf("claimSteeringCarrierTurn claimed turn %q while SteeringHeld is set; the parked steer is delivered to a turn the Stop just ended", claimedID)
	}

	// A parked steer must not make the session look busy: WireState reports
	// idle, because nothing will move the steer until the user acts.
	if got := sess.WireState(); got != string(SessionIdle) {
		t.Fatalf("WireState with a parked steer = %q, want %q; a parked steer is waiting on the user, not work in progress", got, SessionIdle)
	}
}

// TestTurnStartReleasesTheParkedSteer is the release half: a user-initiated
// turn/start clears SteeringHeld, so the opening turn drains the parked steer
// at its boundary and delivers it to the model.
func TestTurnStartReleasesTheParkedSteer(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()
	serveSession(t, sess)

	runningStartTurn(t, sess, "running-turn", "do the thing")
	if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-mid-round",
		Input:            []appwire.InputItem{{Type: "text", Text: "actually do it this way"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	cancels := 0
	if _, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "stop-over-pending-steering",
	}, func() { cancels++ }); err != nil {
		t.Fatalf("Stop with a steer in flight was refused: %v", err)
	}
	if cancels != 1 {
		t.Fatalf("Stop cancelled %d times, want exactly 1", cancels)
	}
	if !sess.clientMutations.Committed().SteeringHeld {
		t.Fatal("precondition: Stop did not set SteeringHeld")
	}

	// The user speaks again. turn/start is the user asking for something to
	// run, so the wait the Stop started is over -- for the queue AND the steer.
	if _, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "start-after-stop",
		Input:            []appwire.InputItem{{Type: "text", Text: "next turn"}},
	}); err != nil {
		t.Fatalf("turn/start after the Stop: %v", err)
	}

	// The gate is cleared.
	if sess.clientMutations.Committed().SteeringHeld {
		t.Fatal("turn/start did not clear SteeringHeld; the parked steer stays parked even after the user asked for a turn to run")
	}

	// wakeForPendingSteering now fires again -- the steer is no longer parked,
	// so the opening turn will drain it at its boundary.
	var mu sync.Mutex
	wakes := 0
	sess.SetPendingUserInputWakeFunc(func() {
		mu.Lock()
		wakes++
		mu.Unlock()
	})
	sess.wakeForPendingSteering()
	mu.Lock()
	if wakes == 0 {
		t.Fatal("wakeForPendingSteering did not fire after SteeringHeld was cleared; the parked steer is never delivered")
	}
	mu.Unlock()
}

// TestStopParksPendingUserSteering_GuardMutation pins that the SteeringHeld
// guard in wakeForPendingSteering is load-bearing: deleting it turns this test
// red. Run with the guard removed from wakeForPendingSteering and the wake
// fires while held, which the assertion rejects.
//
// This is the mutation test for requirement (c): deleting the SteeringHeld
// guard turns a test red.
func TestStopParksPendingUserSteering_GuardMutation(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()
	serveSession(t, sess)

	runningStartTurn(t, sess, "running-turn", "do the thing")
	if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-mid-round",
		Input:            []appwire.InputItem{{Type: "text", Text: "actually do it this way"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	cancels := 0
	if _, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "stop-over-pending-steering",
	}, func() { cancels++ }); err != nil {
		t.Fatalf("Stop with a steer in flight was refused: %v", err)
	}
	if !sess.clientMutations.Committed().SteeringHeld {
		t.Fatal("precondition: Stop did not set SteeringHeld")
	}

	var mu sync.Mutex
	wakes := 0
	sess.SetPendingUserInputWakeFunc(func() {
		mu.Lock()
		wakes++
		mu.Unlock()
	})

	// This is the call site the guard protects: the interrupt's tail calls it
	// unconditionally, and so does every steer/drain/promote path. With the guard
	// in place it no-ops while held; without the guard it fires and the parked
	// steer restarts the session.
	sess.wakeForPendingSteering()

	mu.Lock()
	defer mu.Unlock()
	if wakes != 0 {
		t.Fatalf("the SteeringHeld guard in wakeForPendingSteering is missing: the wake fired %d time(s) while the steer is parked, restarting the session and delivering the steer the user just stopped", wakes)
	}
}

// TestTurnStartClearMutation pins that the SteeringHeld clear on turn/start is
// load-bearing: deleting it turns this test red. Run with the
// `snapshot.SteeringHeld = false` line removed from AcceptClientMutationStart
// and the gate stays set after turn/start, which the assertion rejects.
//
// This is the mutation test for requirement (d): deleting a clear turns a test
// red.
func TestTurnStartClearMutation(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()
	serveSession(t, sess)

	runningStartTurn(t, sess, "running-turn", "do the thing")
	if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-mid-round",
		Input:            []appwire.InputItem{{Type: "text", Text: "actually do it this way"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	cancels := 0
	if _, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "stop-over-pending-steering",
	}, func() { cancels++ }); err != nil {
		t.Fatalf("Stop with a steer in flight was refused: %v", err)
	}
	if !sess.clientMutations.Committed().SteeringHeld {
		t.Fatal("precondition: Stop did not set SteeringHeld")
	}

	if _, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "start-after-stop",
		Input:            []appwire.InputItem{{Type: "text", Text: "next turn"}},
	}); err != nil {
		t.Fatalf("turn/start after the Stop: %v", err)
	}

	if sess.clientMutations.Committed().SteeringHeld {
		t.Fatal("the SteeringHeld clear on turn/start is missing: the gate stays set after the user asked for a turn to run, so the parked steer is never delivered")
	}
}

// TestASecondSteerReleasesThePark pins the lifecycle ruling of 2026-11-09
// (issue #191): any new user activity re-engages a held or parked turn. The
// #146 RCA called a clear on AcceptClientMutationSteer's accept path a trap,
// because a steer arriving while a Stop's hold was set would wake the rail and
// deliver the steer the user had just stopped. The ruling settles that trade
// the other way: the second steer IS the user speaking again, so it releases
// both holds and the wake delivers the steering they asked to send.
func TestASecondSteerReleasesThePark(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()
	serveSession(t, sess)

	runningStartTurn(t, sess, "running-turn", "do the thing")
	if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-one",
		Input:            []appwire.InputItem{{Type: "text", Text: "first redirect"}},
	}); err != nil {
		t.Fatalf("first steer: %v", err)
	}
	if _, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "stop-over-steering",
	}, func() {}); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if !sess.clientMutations.Committed().SteeringHeld || !sess.clientMutations.Committed().QueueHeld {
		t.Fatal("precondition: Stop did not park both the steering and the queue")
	}

	var mu sync.Mutex
	wakes := 0
	sess.SetPendingUserInputWakeFunc(func() {
		mu.Lock()
		wakes++
		mu.Unlock()
	})
	// Installing the wake while both holds are set must not fire: a parked
	// rail waits on the user, not on the daemon.
	mu.Lock()
	if wakes != 0 {
		t.Fatalf("installing the pending-input wake fired %d time(s) while the Stop's holds were set", wakes)
	}
	mu.Unlock()

	if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-two",
		Input:            []appwire.InputItem{{Type: "text", Text: "second redirect"}},
	}); err != nil {
		t.Fatalf("second steer: %v", err)
	}

	if sess.clientMutations.Committed().SteeringHeld {
		t.Fatal("a second steer left SteeringHeld set: the user spoke again and the parked steering still waits on them")
	}
	if sess.clientMutations.Committed().QueueHeld {
		t.Fatal("a second steer left QueueHeld set: the message the Stop parked stays parked after the user re-engaged")
	}
	mu.Lock()
	if wakes == 0 {
		t.Fatal("the second steer did not wake the runnable steering; the user's re-engagement would sit undelivered")
	}
	mu.Unlock()
}

// TestDrainAsSteerReleasesTheParkedSteer is drainAsSteer's half of "sending
// again releases a held steer" (RCA clear-trigger list). The queued entry is
// added BEFORE the Stop so this test exercises drainAsSteer's own clear, not
// turn/queue's.
func TestDrainAsSteerReleasesTheParkedSteer(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()
	serveSession(t, sess)

	runningStartTurn(t, sess, "running-turn", "do the thing")
	queueOneMutation(t, sess, "queued-behind", "and then this")
	if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-mid-round",
		Input:            []appwire.InputItem{{Type: "text", Text: "actually do it this way"}},
	}); err != nil {
		t.Fatalf("steer: %v", err)
	}
	if _, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "stop-over-both",
	}, func() {}); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if !sess.clientMutations.Committed().SteeringHeld || !sess.clientMutations.Committed().QueueHeld {
		t.Fatal("precondition: Stop did not park both the queue and the steer")
	}

	revision := sess.clientMutations.Snapshot().QueueRevision
	if _, err := sess.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{
		ClientMutationID:      "drain-after-stop",
		ExpectedQueueRevision: revision,
	}); err != nil {
		t.Fatalf("drainAsSteer: %v", err)
	}

	if sess.clientMutations.Committed().SteeringHeld {
		t.Fatal("drainAsSteer left SteeringHeld set: the user asked for the queue to run, and the parked steer should release with it")
	}
}

// TestPromoteQueuedAsSteerReleasesTheParkedSteer is promoteQueuedAsSteer's
// half of the same clear-trigger list.
func TestPromoteQueuedAsSteerReleasesTheParkedSteer(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()
	serveSession(t, sess)

	runningStartTurn(t, sess, "running-turn", "do the thing")
	queueOneMutation(t, sess, "queued-behind", "and then this")
	if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-mid-round",
		Input:            []appwire.InputItem{{Type: "text", Text: "actually do it this way"}},
	}); err != nil {
		t.Fatalf("steer: %v", err)
	}
	if _, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "stop-over-both",
	}, func() {}); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if !sess.clientMutations.Committed().SteeringHeld || !sess.clientMutations.Committed().QueueHeld {
		t.Fatal("precondition: Stop did not park both the queue and the steer")
	}

	if _, err := sess.AcceptClientMutationPromoteQueuedAsSteer(appwire.TurnPromoteQueuedAsSteerParams{
		ClientMutationID: "promote-after-stop",
		Index:            0,
	}); err != nil {
		t.Fatalf("promoteQueuedAsSteer: %v", err)
	}

	if sess.clientMutations.Committed().SteeringHeld {
		t.Fatal("promoteQueuedAsSteer left SteeringHeld set: the user picked something to run now, and the parked steer should release with it")
	}
}

// TestAHeldSteerSurvivesRestart pins restart safety (#174): SteeringHeld is a
// plain field on the durable snapshot, deliberately with no process-local
// mirror (the QueueHeld review found the first attempt at that pattern
// drifting on three of four writers). It must survive a full daemon restart
// through the production resume path, and the claim gate must still refuse
// after restore.
func TestAHeldSteerSurvivesRestart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	id := sess.ID()
	serveSession(t, sess)

	runningStartTurn(t, sess, "running-turn", "do the thing")
	if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-mid-round",
		Input:            []appwire.InputItem{{Type: "text", Text: "actually do it this way"}},
	}); err != nil {
		t.Fatalf("steer: %v", err)
	}
	if _, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "stop-over-steering",
	}, func() {}); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if !sess.clientMutations.Committed().SteeringHeld {
		t.Fatal("precondition: Stop did not set SteeringHeld")
	}
	sess.Close()

	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()

	if !restored.clientMutations.Committed().SteeringHeld {
		t.Fatal("SteeringHeld did NOT survive a restart: the parked steer will be delivered on the next wake after restore")
	}
	if !restored.hasPendingUserSteering() {
		t.Fatal("the restored session lost the parked user steer entirely")
	}
	if claimedID, ok := restored.claimSteeringCarrierTurn(); ok {
		t.Fatalf("claimSteeringCarrierTurn claimed turn %q on a freshly restored session with SteeringHeld set", claimedID)
	}
}

// TestParkedSteerStillProjectsAsAccepted is the wire-visibility half of
// Option C (#146): the parked steer must keep projecting as a
// PendingMutation with ExecutionState=="accepted" (never "claimed"), the
// state ClientMutationProjection's own exclusion only drops for
// method==turn/start||turn/queue AND state==incorporated -- so PendingChips
// keeps rendering it.
func TestParkedSteerStillProjectsAsAccepted(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()
	serveSession(t, sess)

	runningStartTurn(t, sess, "running-turn", "do the thing")
	if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-mid-round",
		Input:            []appwire.InputItem{{Type: "text", Text: "actually do it this way"}},
	}); err != nil {
		t.Fatalf("steer: %v", err)
	}
	if _, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "stop-over-steering",
	}, func() {}); err != nil {
		t.Fatalf("stop: %v", err)
	}

	_, pending := sess.ClientMutationProjection()
	var found *appwire.PendingMutation
	for i := range pending {
		if pending[i].ClientMutationID == "steer-mid-round" {
			found = &pending[i]
		}
	}
	if found == nil {
		t.Fatal("the parked steer disappeared from ClientMutationProjection's PendingMutations -- PendingChips has nothing to render")
	}
	if found.ExecutionState != "accepted" {
		t.Fatalf("parked steer ExecutionState = %q, want %q (never claimed while held)", found.ExecutionState, "accepted")
	}
}

// TestDrainJobTreeDoesNotHangWithAHeldSteer guards the exit path: DrainJobTree
// must not hang or spin forever with SteeringHeld set and a steer durably
// pending, since neither treeHasOutstandingWork nor drainSubtreeIsStalled
// have any notion of queue/steering state -- the drain must simply see
// nothing outstanding and return.
func TestDrainJobTreeDoesNotHangWithAHeldSteer(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()
	serveSession(t, sess)

	runningStartTurn(t, sess, "running-turn", "do the thing")
	if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-mid-round",
		Input:            []appwire.InputItem{{Type: "text", Text: "actually do it this way"}},
	}); err != nil {
		t.Fatalf("steer: %v", err)
	}
	if _, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "stop-over-steering",
	}, func() {}); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if !sess.clientMutations.Committed().SteeringHeld {
		t.Fatal("precondition: Stop did not set SteeringHeld")
	}

	// TRIPWIRE: this test awaits the real completion signal (done, below) --
	// testwait.Budget is the shared hang ceiling: a hang guard only, sitting
	// well above the sub-millisecond work this session actually has (no
	// managed jobs, no delegates), so it fires only if DrainJobTree genuinely
	// wedges.
	ctx, cancel := context.WithTimeout(context.Background(), testwait.Budget(t))
	defer cancel()
	done := make(chan struct{})
	var result string
	var err error
	go func() {
		result, err = sess.DrainJobTree(ctx)
		close(done)
	}()
	select {
	case <-done:
		if err != nil {
			t.Fatalf("DrainJobTree returned an error with steering held: %v", err)
		}
		if result != "" {
			t.Fatalf("DrainJobTree ran a turn (%q) it should not have with nothing outstanding but a held steer", result)
		}
	case <-ctx.Done():
		t.Fatal("DrainJobTree hung with SteeringHeld set and a pending user steer -- exit would SIGKILL the child instead of returning")
	}
}

// TestStopWithNothingToParkLeavesTheSteeringRailOpen is issue #710: the Stop
// in the live turn-control e2e had no pending user steering to park, armed
// SteeringHeld anyway, and the armed gate then swallowed the steer the user
// sent AFTERWARDS -- accepted with an Applied receipt, never delivered to the
// model, never written to the transcript a user reads the session back from.
//
// The hold exists to stop a Stop's own steer being delivered anyway (#174).
// With nothing pending there is no such steer, so arming the gate can only
// catch one the Stop never saw.
func TestStopWithNothingToParkLeavesTheSteeringRailOpen(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()
	serveSession(t, sess)

	runningStartTurn(t, sess, "running-turn", "do the thing")
	if sess.hasPendingUserSteering() {
		t.Fatal("this test is not in the state it means to be: user steering is already pending before the Stop")
	}

	if _, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "stop-with-nothing-to-park",
	}, func() {}); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if sess.clientMutations.Committed().SteeringHeld {
		t.Fatal("a Stop with no pending user steering armed SteeringHeld: the gate now parks whatever the user steers next, which is not what the Stop cancelled")
	}

	// The pending-user-input wake is the only thing that runs a steer with no
	// turn to land in. Install it after the Stop so the count reflects only
	// the steer sent afterwards.
	var mu sync.Mutex
	wakes := 0
	sess.SetPendingUserInputWakeFunc(func() {
		mu.Lock()
		wakes++
		mu.Unlock()
	})

	if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-after-the-stop",
		Input:            []appwire.InputItem{{Type: "text", Text: "now do it this way instead"}},
	}); err != nil {
		t.Fatalf("steer after the Stop: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if wakes == 0 {
		t.Fatal("nothing woke for a steer sent after the Stop: the daemon accepted it and it will never reach the model or the transcript")
	}
}

// TestARestoredHoldOverAnEmptyRailIsReleased is #710's upgrade half. The
// unconditional Stop parked steering with nothing to park, and that hold
// outlives the fix on disk: restore reads it back and every steer the session
// accepts from then on is parked behind a gate naming nothing, delivered
// never. Setting the flag conditionally is not enough -- it has to be
// normalized from what is actually pending, on Stop and on restore.
func TestARestoredHoldOverAnEmptyRailIsReleased(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	id := sess.ID()
	serveSession(t, sess)

	// Exactly what the old `snapshot.SteeringHeld = true` left on disk after a
	// Stop with an empty steering rail.
	if err := sess.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.SteeringHeld = true
		return nil
	}); err != nil {
		t.Fatalf("persist the stale hold: %v", err)
	}
	if sess.hasPendingUserSteering() {
		t.Fatal("this test is not in the state it means to be: user steering is pending, so the hold would not be stale")
	}
	sess.Close()

	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()

	if restored.clientMutations.Committed().SteeringHeld {
		t.Fatal("a persisted hold naming no pending steering survived restore: every steer this session accepts from here is parked behind it and never delivered")
	}

	// And the consequence the flag governs: a steer sent after the restore can
	// claim a carrier turn, so something will actually run it.
	if _, err := restored.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-after-the-restore",
		Input:            []appwire.InputItem{{Type: "text", Text: "do it this way instead"}},
	}); err != nil {
		t.Fatalf("steer after the restore: %v", err)
	}
	if _, ok := restored.claimSteeringCarrierTurn(); !ok {
		t.Fatal("the steer sent after the restore cannot claim a carrier turn: it was accepted and will never reach the model or the transcript")
	}
}

// TestStopParksSteeringPoppedButNotYetIncorporated closes the window between
// a steer's pop and its transcript append. The store keeps the steer accepted
// until consumeSteeringMessage records the append, so a steer sitting in that
// window is still deliverable across a restart, and a Stop must park it
// rather than let it through on the next wake (#174).
func TestStopParksSteeringPoppedButNotYetIncorporated(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	id := sess.ID()
	serveSession(t, sess)

	runningStartTurn(t, sess, "running-turn", "do the thing")
	if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-mid-round",
		Input:            []appwire.InputItem{{Type: "text", Text: "actually do it this way"}},
	}); err != nil {
		t.Fatalf("steer: %v", err)
	}

	// The window itself: popped, transcript entry not yet appended.
	msg, ok := sess.popSteeringHead()
	if !ok {
		t.Fatal("popSteeringHead found no steering; this test is not in the state it means to be")
	}
	if msg.ClientMutationID != "steer-mid-round" {
		t.Fatalf("popSteeringHead took %q, want the user's steer", msg.ClientMutationID)
	}
	if state := sess.clientMutations.Snapshot().PendingExecutions["steer-mid-round"].ExecutionState; state != "accepted" {
		t.Fatalf("the popped steer reads %q, want accepted; this test is not in the window it means to be", state)
	}

	if _, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "stop-over-claimed-steering",
	}, func() {}); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if !sess.clientMutations.Committed().SteeringHeld {
		t.Fatal("a Stop landing while the steer was popped but not yet incorporated armed no hold: the steer the user stopped is delivered on the next wake anyway")
	}
	sess.Close()

	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()

	if !restored.hasPendingUserSteering() {
		t.Fatal("restore did not queue the never-appended steer; this test no longer covers the window it names")
	}
	if !restored.clientMutations.Committed().SteeringHeld {
		t.Fatal("the hold did not survive the restart, so the steer is delivered on the next wake")
	}
	if claimedID, ok := restored.claimSteeringCarrierTurn(); ok {
		t.Fatalf("claimSteeringCarrierTurn claimed turn %q after restore: the steer the Stop should have parked runs anyway", claimedID)
	}
}

// TestStopOnACarrierParksItsUnrecordedSteerAndTheHoldNamesIt: a Stop that
// cancels a carrier whose steer was popped but never appended parks that
// steer -- it is still accepted in the store and the user's next run carries
// it -- and the hold it arms names that steer, not nothing (#710).
func TestStopOnACarrierParksItsUnrecordedSteerAndTheHoldNamesIt(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()
	serveSession(t, sess)

	if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-with-no-turn",
		Input:            []appwire.InputItem{{Type: "text", Text: "do it this way"}},
	}); err != nil {
		t.Fatalf("steer: %v", err)
	}
	carrier, ok := sess.claimSteeringCarrierTurn()
	if !ok {
		t.Fatal("the steer could not claim a carrier turn; this test is not in the state it means to be")
	}
	msg, ok := sess.popSteeringHead()
	if !ok || msg.ClientMutationID != "steer-with-no-turn" {
		t.Fatalf("popSteeringHead took %q (ok=%v), want the carrier's own steer", msg.ClientMutationID, ok)
	}

	response, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "stop-the-carrier",
	}, func() {})
	if err != nil {
		t.Fatalf("stop against the carrier turn: %v", err)
	}
	if response.Receipt.TurnID != carrier {
		t.Fatalf("the Stop cancelled turn %q, want the carrier turn %q; the exclusion this test names would not apply", response.Receipt.TurnID, carrier)
	}
	// No append ever landed here, so the steer is still accepted in the
	// store at finalization: the Stop parks it (reconcileClientSteering rule
	// 2). The hold names that steer -- it is not the hold naming nothing
	// that #710 forbids.
	snapshot := sess.clientMutations.Snapshot()
	if state := snapshot.PendingExecutions["steer-with-no-turn"].ExecutionState; state != "accepted" {
		t.Fatalf("the carrier's steer reads %q after the Stop, want accepted", state)
	}
	if !snapshot.SteeringHeld {
		t.Fatal("the Stop finalized without parking the steer the carrier never recorded: the next wake would deliver what the user just stopped")
	}
	if !snapshotHasPendingUserSteering(&snapshot) {
		t.Fatal("the hold names nothing: exactly the hold #710 forbids")
	}
}

// claimSteeringCarrierTurn is the tests' shorthand for claimSteeringCarrierInput
// when only the reserved turn id the claim published matters.
func (s *Session) claimSteeringCarrierTurn() (turnID string, ok bool) {
	carrier, _ := s.claimSteeringCarrierInput()
	return carrier.StableTurnID, carrier.SteeringCarrier
}

const parkedSteerText = "actually do it this way"

// steerThenStop leaves s as a person leaves it who steers a running turn and
// stops it before the turn takes the steer: at rest, with "steer-parked" held.
// Messages in queued wait in the queue since before the Stop.
func steerThenStop(t *testing.T, s *Session, queued ...string) {
	t.Helper()
	runningStartTurn(t, s, "running-turn", "do the thing")
	for _, id := range queued {
		queueOneMutation(t, s, id, "text of "+id)
	}
	if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-parked",
		Input:            []appwire.InputItem{{Type: "text", Text: parkedSteerText}},
	}); err != nil {
		t.Fatalf("steer: %v", err)
	}
	if _, err := s.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "stop-over-steering",
	}, func() {}); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if !s.clientMutations.Committed().SteeringHeld {
		t.Fatal("precondition: the Stop did not hold the steer")
	}
}

// runNoticeTurn ends a background job and runs the wake its notice sends.
func runNoticeTurn(t *testing.T, s *Session) {
	t.Helper()
	enqueueCompletedJobNotification(t, s, "job_ended")
	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("ProcessInputKind(EntryNotification): %v", err)
	}
}

func requireSteerParked(t *testing.T, s *Session) {
	t.Helper()
	if owner, delivered := steeringTurnOwner(s, "steer-parked"); delivered {
		t.Fatalf("turn %q took the parked steer", owner)
	}
	if !s.clientMutations.Committed().SteeringHeld {
		t.Fatal("the Stop's hold is gone although the person has not written again")
	}
	_, pending := s.ClientMutationProjection()
	shown := 0
	for _, p := range pending {
		if p.ClientMutationID == "steer-parked" && p.ExecutionState == "accepted" {
			shown++
		}
	}
	if shown != 1 {
		t.Fatalf("clients are shown the parked steer %d times, want once: %+v", shown, pending)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	queued := 0
	for _, msg := range s.inbox.steeringQueue {
		if msg.ClientMutationID == "steer-parked" {
			queued++
		}
	}
	if queued != 1 {
		t.Fatalf("the parked steer is queued %d times, want once", queued)
	}
}

// deliveredSteers lists the client steers the history holds, in order.
func deliveredSteers(s *Session) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []string
	for _, turn := range s.history {
		if turn.Kind == schema.TurnSteering && turn.ClientMutationID != "" {
			ids = append(ids, turn.ClientMutationID)
		}
	}
	return ids
}

// A job's notice begins a turn after a Stop. Neither its start nor a round
// boundary may take the steer the Stop parked, and the session rests after it.
func TestNoticeTurnLeavesTheParkedSteer(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai",
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(agenttest.CommunicateCallArgs("report", map[string]any{"content": "so far", "next": "send_and_continue"}))
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("read the notice") },
	)
	s := newTestSessionForEnvctx(t, withAdapter(adapter))
	serveSessionWithMutationStore(t, s)
	steerThenStop(t, s)

	runNoticeTurn(t, s)
	if n := len(adapter.Requests()); n != 2 {
		t.Fatalf("the notice's turn made %d model requests, want its two rounds", n)
	}
	for i, req := range adapter.Requests() {
		if requestContainsText(req, parkedSteerText) {
			t.Fatalf("model request %d of the notice's turn carries the parked steer", i+1)
		}
	}
	requireSteerParked(t, s)
	if got := s.WireState(); got != string(SessionIdle) {
		t.Fatalf("WireState = %q, want %q", got, SessionIdle)
	}
}

// One notice costs one model request: the parked steer begins no turn of its
// own, at the end of the notice's turn or at a wake that brings no news.
func TestNoticeBesideAParkedSteerCostsOneRequest(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai", repeatFinalResponse(4, "read the notice")...)
	s := newTestSessionForEnvctx(t, withAdapter(adapter))
	serveSessionWithMutationStore(t, s)
	steerThenStop(t, s)

	runNoticeTurn(t, s)
	for range 3 {
		// The notice of a job no record names has nothing to deliver.
		s.enqueueJobNotification(jobNotification{JobID: "job_unknown", JobType: "shell", Status: "completed"})
		if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
			t.Fatalf("wake without news: %v", err)
		}
	}
	if n := len(adapter.Requests()); n != 1 {
		t.Fatalf("one notice cost %d model requests, want 1", n)
	}
	requireSteerParked(t, s)
}

// A person who writes while the notice's turn runs ends the wait, and the next
// round takes the steer ahead of steering accepted after it.
func TestWritingDuringANoticeTurnReleasesTheParkedSteer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		write func(*Session) error
		want  []string
	}{
		{"queue", func(s *Session) error {
			_, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "wrote", Input: []appwire.InputItem{{Type: "text", Text: "go on"}}})
			return err
		}, []string{"steer-parked"}},
		{"steer", func(s *Session) error {
			_, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: "wrote", Input: []appwire.InputItem{{Type: "text", Text: "go on"}}})
			return err
		}, []string{"steer-parked", "wrote"}},
		{"promote", func(s *Session) error {
			snapshot := s.clientMutations.Snapshot()
			_, err := s.AcceptClientMutationPromoteQueuedAsSteer(appwire.TurnPromoteQueuedAsSteerParams{
				ClientMutationID: "wrote", ExpectedEntryID: snapshot.InputQueue[0].ID,
			})
			return err
		}, []string{"steer-parked", "wrote"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var s *Session
			var wrote error
			adapter := newFakeAdapter("openai", append([]func(llm.Request) llm.Response{
				func(llm.Request) llm.Response {
					wrote = tc.write(s)
					return agenttest.ToolCallResponse(agenttest.CommunicateCallArgs("report", map[string]any{"content": "so far", "next": "send_and_continue"}))
				},
			}, repeatFinalResponse(4, "done")...)...)
			s = newTestSessionForEnvctx(t, withAdapter(adapter))
			serveSessionWithMutationStore(t, s)
			steerThenStop(t, s, "queued-before-stop")

			runNoticeTurn(t, s)
			if wrote != nil {
				t.Fatalf("%s during the notice's turn: %v", tc.name, wrote)
			}
			requests := adapter.Requests()
			if len(requests) < 2 || requestContainsText(requests[0], parkedSteerText) || !requestContainsText(requests[1], parkedSteerText) {
				t.Fatalf("the steer did not arrive with the round after the person wrote (%d requests)", len(requests))
			}
			if got := deliveredSteers(s); !slices.Equal(got, tc.want) {
				t.Fatalf("delivered steers = %v, want %v", got, tc.want)
			}
		})
	}
}

// What nobody parked passes a parked steer: the daemon's own steering and a
// human-note edit, which the store keeps under a mutation id too. The steer
// left behind lends the turn no lineage.
func TestUnparkedSteeringPassesAParkedSteer(t *testing.T) {
	t.Parallel()
	s := newQueuePersistTestSession(t, t.TempDir())
	defer s.Close()
	serveSessionWithMutationStore(t, s)
	steerThenStop(t, s)
	if _, err := s.SetHumanNote("note-edit", "remember the milk"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	s.mu.Lock()
	for i := range s.inbox.steeringQueue {
		if s.inbox.steeringQueue[i].ClientMutationID == "steer-parked" {
			s.inbox.steeringQueue[i].Provenance = provenance.WithSessionMessage(nil, "local:other", "lineage")
		}
	}
	s.mu.Unlock()
	if err := s.steerKind("a task changed", events.SteeringKindNotification); err != nil {
		t.Fatalf("daemon steering: %v", err)
	}

	if !s.hasPendingSteering() {
		t.Fatal("steering that nobody parked does not count as deliverable")
	}
	s.injectDrainedSteering()
	if got := deliveredSteers(s); !slices.Equal(got, []string{"note-edit"}) {
		t.Fatalf("delivered client steering = %v, want the note alone", got)
	}
	if s.activeCausalProvenance() != nil {
		t.Fatal("the steer left behind lent its lineage to the turn")
	}
	if s.hasPendingSteering() {
		t.Fatal("the parked steer counts as deliverable")
	}
	requireSteerParked(t, s)
}

// A daemon that dies while the notice's turn runs leaves the steer parked, and
// the person's next message carries it once.
func TestAParkedSteerSurvivesACrashDuringANoticeTurn(t *testing.T) {
	t.Parallel()
	crashed := t.TempDir()
	var s *Session
	var copied error
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
		copied = errors.Join(s.autoSaveMeta(), os.CopyFS(crashed, os.DirFS(s.stateDir)))
		return agenttest.FinalResponse("read the notice")
	})
	s = newTestSessionForEnvctx(t, withAdapter(adapter))
	serveSessionWithMutationStore(t, s)
	steerThenStop(t, s)
	runNoticeTurn(t, s)
	if copied != nil {
		t.Fatalf("copy the state of the running turn: %v", copied)
	}

	restored := restoreWithScriptedModel(t, crashed, s.ID())
	requireSteerParked(t, restored)
	if restored.hasPendingSteering() {
		t.Fatal("the restored steer counts as deliverable while it is parked")
	}
	if _, err := restored.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "start-after-crash",
		Input:            []appwire.InputItem{{Type: "text", Text: "carry on"}},
	}); err != nil {
		t.Fatalf("start: %v", err)
	}
	if _, _, err := restored.ProcessClientMutationStart(context.Background(), nil); err != nil {
		t.Fatalf("ProcessClientMutationStart: %v", err)
	}
	if got := deliveredSteers(restored); !slices.Equal(got, []string{"steer-parked"}) {
		t.Fatalf("delivered steers = %v, want the parked one once", got)
	}
}

// A Stop can land after a carrier turn opened and before it takes its steer.
// The steer stays parked, and the turn ends as a stopped one, not as a failed
// delivery.
func TestStopBeforeACarrierTakesItsSteerIsNoFailure(t *testing.T) {
	t.Parallel()
	s := newQueuePersistTestSession(t, t.TempDir())
	defer s.Close()
	serveSessionWithMutationStore(t, s)
	if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-parked",
		Input:            []appwire.InputItem{{Type: "text", Text: parkedSteerText}},
	}); err != nil {
		t.Fatalf("steer: %v", err)
	}
	carrier, err := s.claimSteeringCarrierInput()
	if err != nil || !carrier.SteeringCarrier {
		t.Fatalf("claim the carrier: %+v, %v", carrier, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := s.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "stop-the-carrier",
	}, cancel); err != nil {
		t.Fatalf("stop: %v", err)
	}

	if err := s.acceptSteeringCarrierInput(ctx, queuedClientMutationIdentity{
		ClientMutationID: carrier.ClientMutationID, StableTurnID: carrier.StableTurnID, SteeringCarrier: true,
	}); err != nil {
		t.Fatalf("the stopped carrier reports %v", err)
	}
	s.mu.Lock()
	failed := slices.ContainsFunc(s.history, func(turn schema.Turn) bool { return turn.Kind == schema.TurnFailure })
	s.mu.Unlock()
	if failed {
		t.Fatal("the stopped carrier is recorded as a failed turn")
	}
	requireSteerParked(t, s)
}
