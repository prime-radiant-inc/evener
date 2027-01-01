package agent

import (
	"context"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/appwire"
)

// Control is session-scoped: steer, queue and stop apply to whatever the
// session is running, not to a turn the client names. By the time a user's
// intent reaches the daemon the session may well be on a later turn, and that
// is fine -- the intent should apply as soon as possible rather than bounce.
// Each scope test here seeds a running turn the client never saw and issues
// control that does not name it.
//
// Accepting a control mutation is only half of landing it. Queue, drain and
// promote are accepted against an idle session, and an idle session is parked
// awaiting input, so nothing runs what they just accepted. The receipt says
// Applied and the message sits there.
//
// Every one of these wakes is unconditional on turn state rather than gated on
// "is a turn running", because that gate loses a race it cannot win: a turn can
// pass its final drain and still own the turn id, so a mutation arriving in that
// window would be skipped and never looked at again. The replay branch wakes for
// the same reason -- a retry of something accepted but never delivered has to
// provoke delivery, because replay is idempotent in the store and useless to the
// user without it.

// seedRunningTurn gives s a durable running turn the client never named.
func seedRunningTurn(t *testing.T, s *Session) string {
	t.Helper()
	if err := s.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	var running string
	if err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.NextTurnSequence++
		snapshot.ActiveTurnID = appwire.ClientMutationTurnID(snapshot.NextTurnSequence)
		running = snapshot.ActiveTurnID
		return nil
	}); err != nil {
		t.Fatalf("seed a running turn: %v", err)
	}
	return running
}

// countingWake installs a notify func and returns a reader for its count.
func countingWake(t *testing.T, s *Session) func() int {
	t.Helper()
	var mu sync.Mutex
	notifies := 0
	s.SetNotifyFunc(func() {
		mu.Lock()
		notifies++
		mu.Unlock()
	})
	return func() int {
		mu.Lock()
		defer mu.Unlock()
		return notifies
	}
}

func TestSteerLandsIntoWhateverTurnIsRunning(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	serveSession(t, s)
	seedRunningTurn(t, s)

	if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "cm-steer-session-scoped",
		Input:            []appwire.InputItem{{Type: "text", Text: "apply this now"}},
	}); err != nil {
		t.Fatalf("steer against the running turn: %v", err)
	}

	snapshot := s.clientMutations.Snapshot()
	if len(snapshot.SteeringOrder) != 1 || snapshot.SteeringOrder[0] != "cm-steer-session-scoped" {
		t.Fatalf("steering order = %v, want the steer queued for delivery", snapshot.SteeringOrder)
	}
}

func TestQueueLandsWhateverTurnIsRunning(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	serveSession(t, s)
	seedRunningTurn(t, s)

	if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "cm-queue-session-scoped",
		Input:            []appwire.InputItem{{Type: "text", Text: "after this one"}},
	}); err != nil {
		t.Fatalf("queue against the running turn: %v", err)
	}

	snapshot := s.clientMutations.Snapshot()
	if len(snapshot.InputQueue) != 1 {
		t.Fatalf("input queue = %v, want the message queued", snapshot.InputQueue)
	}
}

func TestInterruptStopsWhateverTurnIsRunning(t *testing.T) {
	t.Parallel()
	s := newQueuePersistTestSession(t, t.TempDir())
	defer s.Close()

	running := runningStartTurn(t, s, "start-session-scoped-stop", "work on this")

	cancels := 0
	response, err := s.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "cm-interrupt-session-scoped",
	}, func() { cancels++ })
	if err != nil {
		t.Fatalf("interrupt the running turn: %v", err)
	}
	if cancels != 1 {
		t.Fatalf("cancelled %d times, want 1", cancels)
	}
	if response.Receipt.TurnID != running {
		t.Fatalf("receipt turn = %q, want the running turn %q", response.Receipt.TurnID, running)
	}
}

func TestQueueWakesAnIdleSessionToRunIt(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	serveSessionWithMutationStore(t, s)
	notifies := countingWake(t, s)

	params := appwire.TurnQueueParams{
		ClientMutationID: "cm-queue-wake",
		Input:            []appwire.InputItem{{Type: "text", Text: "run me"}},
	}
	if _, err := s.AcceptClientMutationQueue(params); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	if notifies() == 0 {
		t.Fatal("a queue accepted with no turn running woke nothing; the session stays parked and the message never runs")
	}

	// The retry path is the stickier half: it returns the replayed receipt
	// before reaching any delivery, so a client retrying gets Applied again and
	// still provokes nothing.
	before := notifies()
	if _, err := s.AcceptClientMutationQueue(params); err != nil {
		t.Fatalf("replayed AcceptClientMutationQueue: %v", err)
	}
	if notifies() == before {
		t.Fatal("the replayed queue woke nothing; a message stranded by a crash stays stranded however often the client retries")
	}
}

func TestDrainWakesAnIdleSessionToDeliverIt(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	serveSessionWithMutationStore(t, s)
	queueOneMutation(t, s, "cm-queued-for-drain", "drain me")

	notifies := countingWake(t, s)
	// Registering the callback wakes on its own when input is already queued,
	// so measure the increase this drain causes, not the total.
	before := notifies()
	revision := s.clientMutations.Snapshot().QueueRevision
	if _, err := s.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{
		ClientMutationID:      "cm-drain-wake",
		ExpectedQueueRevision: revision,
	}); err != nil {
		t.Fatalf("AcceptClientMutationDrainAsSteer: %v", err)
	}
	if notifies() == before {
		t.Fatal("a drain accepted with no turn running woke nothing; the steering it produced has no drain")
	}

	// An idle session accepts the drain: the queue moves into exactly one
	// pending steer, which the next turn picks up.
	if depth := s.queueDepth(); depth != 0 {
		t.Fatalf("queue depth after an idle drain = %d, want 0", depth)
	}
	if queued := s.clientMutations.Snapshot().InputQueue; len(queued) != 0 {
		t.Fatalf("durable queue after an idle drain = %+v, want empty", queued)
	}
	steering := s.SteeringQueueSnapshot()
	if len(steering) != 1 || steering[0].Text != "drain me" {
		t.Fatalf("pending steering after an idle drain = %+v, want one entry carrying the drained message", steering)
	}
}

func TestPromoteWakesAnIdleSessionToDeliverIt(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	serveSessionWithMutationStore(t, s)
	queueOneMutation(t, s, "cm-queued-for-promote", "promote me")
	entryID := s.clientMutations.Snapshot().InputQueue[0].ID

	notifies := countingWake(t, s)
	// Same as the drain case: registration wakes on the already-queued message.
	before := notifies()
	if _, err := s.AcceptClientMutationPromoteQueuedAsSteer(appwire.TurnPromoteQueuedAsSteerParams{
		ClientMutationID: "cm-promote-wake",
		Index:            0,
		ExpectedEntryID:  entryID,
	}); err != nil {
		t.Fatalf("AcceptClientMutationPromoteQueuedAsSteer: %v", err)
	}
	if notifies() == before {
		t.Fatal("a promote accepted with no turn running woke nothing; the steering it produced has no drain")
	}
}

// TestRestoredQueuedInputWakesWhenTheDaemonAttaches is the crash case, and the
// same one TestRestoredSteeringWakesWhenTheDaemonAttaches covers for steering:
// the process dies after a queue's durable commit, restore rebuilds the input
// queue, and nothing asks the session to run. Registering the notify callback
// is the moment a wake can provably be delivered.
func TestRestoredQueuedInputWakesWhenTheDaemonAttaches(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	serveSessionWithMutationStore(t, s)
	queueOneMutation(t, s, "cm-queued-before-crash", "queued before the crash")
	if s.queueDepth() == 0 {
		t.Fatal("the queue is empty; this test is not in the state it means to be")
	}

	notifies := countingWake(t, s)
	if notifies() == 0 {
		t.Fatal("a session with input already queued did not wake when the daemon attached; the message waits for unrelated input")
	}
}
