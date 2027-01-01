package agent

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// TestRestoredSteeringWakesWhenTheDaemonAttaches closes the crash case the
// retry path cannot reach on its own.
//
// If the process dies after a steer's durable commit and the client never
// retries, restoreDurableClientMutationQueues rebuilds the steering queue at
// startup -- and then nothing asks the session to run. The steer waits for
// whatever the user happens to do next.
//
// The case has two halves and this test covers both, because either one alone
// strands the steer: restore must reconstitute the durable steering into the
// runtime queue, and registering the wake callback must then fire on it.
// SetNotifyFunc is the hook for the second half -- it is the moment the wake
// callback provably exists, and it already fires for every other kind of
// pending work (job notifications, delegate deliveries, root and stable
// attention, watch settlement retries). Steering was simply missing from that
// list.
//
// The crash is real, not simulated: the steer is committed through the
// production durable path, the session is closed, and a fresh one is rebuilt
// from the same state dir through RestoreSessionFromMetaWithConfig -- the same
// function `evener serve --resume` calls.
func TestRestoredSteeringWakesWhenTheDaemonAttaches(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	crashed := newServedQueuePersistSession(t, dir)
	id := crashed.ID()
	// The user's own steer, through the path a client takes. The kind matters:
	// only user steering is work the session owes someone, so only it wakes on
	// attach. Daemon-authored steering is context for the next turn and must
	// not start one -- see TestNoTurnRunsBeforeTheUsersFirstPrompt.
	if err := crashed.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	if _, err := crashed.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "cm-restored-steer",
		Input:            []appwire.InputItem{{Type: "text", Text: "restored steer"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	// The process dies here. The steer is durably committed, no turn ever ran
	// it, and the client never retries.
	crashed.Close()

	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()
	serveSession(t, restored)

	// A diagnostic, not this test's coverage. Five cases in
	// session_queue_persist_test.go already fail if restore stops
	// reconstituting steering, so deleting that line reddens the package with
	// or without this line -- it is here to say WHICH half broke when this test
	// fails, not to hold the half. The wake below is what this test uniquely
	// holds. hasPendingUserSteering, not hasPendingSteering: the wake consults
	// the user-scoped term, so that is the one restore has to have refilled.
	if !restored.hasPendingUserSteering() {
		t.Fatal("restore did not put the durably-committed steer back in the runtime steering queue; nothing downstream can deliver a steer the queue does not hold")
	}

	notifies := countSessionNotifies(restored)
	if notifies() == 0 {
		t.Fatal("a restored session with steering already queued did not wake when the daemon attached; a steer that survived a crash waits for unrelated input")
	}
}

// TestSteerLandsWhenItsTurnAlreadyEnded pins the rule that a steer always
// lands.
//
// The reachable case is a race, not an exotic one. You press Steer while the
// agent is working; between the click and the request arriving, the turn ends.
// The daemon then compares your expectedTurnId against an ActiveTurnID that is
// now empty and rejects with Conflict("turn is not active") -- and per kata
// 2f41 you are told nothing. The thing you typed is simply gone.
//
// A steer typed while the agent works means "take this into account", and the
// user cannot see turn boundaries, so the daemon accepts it into the steering
// queue instead. The steering queue is the existing delivery path: a wake
// proceeds on pending steering alone, with no job notifications involved.
func TestSteerLandsWhenItsTurnAlreadyEnded(t *testing.T) {
	t.Parallel()
	s := newServedMutationSession(t)

	// No turn is running: the one the client aimed at has ended.
	if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "cm-steer-1",
		Input:            []appwire.InputItem{{Type: "text", Text: "also check the tests"}},
	}); err != nil {
		t.Fatalf("a steer whose turn ended under it was refused: %v", err)
	}

	if !s.hasPendingSteering() {
		t.Fatal("the steer was accepted but is not queued for delivery; it would be silently lost")
	}
}

// TestSteerWakesAnIdleSessionToDeliverItself is the other half of the ruling.
// Accepting the steer is not enough: if no turn ever runs, the steering queue
// is never drained and the message is lost more quietly than a rejection would
// have been. The daemon must provoke a turn of its own.
func TestSteerWakesAnIdleSessionToDeliverItself(t *testing.T) {
	t.Parallel()
	s := newServedMutationSession(t)

	notifies := countSessionNotifies(s)

	if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "cm-steer-2",
		Input:            []appwire.InputItem{{Type: "text", Text: "also check the tests"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}

	if notifies() == 0 {
		t.Fatal("a steer accepted with no turn running woke nothing; the steering queue has no drain, so the message waits forever")
	}
}

// TestSteerWakesEvenWhileATurnIsRunning covers the race that killed the
// obvious optimisation. Gating the wake on "no turn is running" looks free --
// the round loop drains steering between rounds, so why kick? -- but a turn can
// pass its FINAL steering drain and still own the turn id. A steer arriving in
// that window is skipped by the gate and then never looked at again, because
// the turn releases its id without rechecking steering.
//
// An unneeded kick is cheap: the wake finds nothing and no-ops. A missed one
// loses what the user typed.
func TestSteerWakesEvenWhileATurnIsRunning(t *testing.T) {
	t.Parallel()
	s := newServedMutationSession(t)
	if err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.NextTurnSequence++
		snapshot.ActiveTurnID = appwire.ClientMutationTurnID(snapshot.NextTurnSequence)
		return nil
	}); err != nil {
		t.Fatalf("seed a running turn: %v", err)
	}

	notifies := countSessionNotifies(s)

	if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "cm-steer-running",
		Input:            []appwire.InputItem{{Type: "text", Text: "mid-turn steer"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationSteer against the running turn: %v", err)
	}

	if notifies() == 0 {
		t.Fatal("a steer accepted during a turn woke nothing; if that turn had already passed its final drain, the steer is never looked at again")
	}
}

// TestSteerRetryStillProvokesDelivery is the crash case. The store commits, the
// process dies before the wake, and the client retries with the same
// clientMutationId. The store replays idempotently and returns early -- which
// is correct for the record and useless for the user, because the steer is
// still sitting undelivered. Replay is idempotent in the store; the wake is
// what makes it idempotent in effect.
func TestSteerRetryStillProvokesDelivery(t *testing.T) {
	t.Parallel()
	s := newServedMutationSession(t)

	params := appwire.TurnSteerParams{
		ClientMutationID: "cm-steer-retry",
		Input:            []appwire.InputItem{{Type: "text", Text: "retried steer"}},
	}
	if _, err := s.AcceptClientMutationSteer(params); err != nil {
		t.Fatalf("first accept: %v", err)
	}

	notifies := countSessionNotifies(s)

	if _, err := s.AcceptClientMutationSteer(params); err != nil {
		t.Fatalf("retry of the same steer: %v", err)
	}

	if notifies() == 0 {
		t.Fatal("the retry replayed the record and woke nothing; a steer stranded by a crash stays stranded no matter how often the client retries")
	}
}

// TestReattachedSteerAppendsOneEntryPerAcceptedMutation accepts a steer, drops
// the daemon before it runs, attaches a replacement, lets its carrier deliver
// the steer, then runs a following turn/start. It pins the invariant both
// append paths owe: one accepted client mutation appends exactly one transcript
// entry, and a steer's entry is STEERING, never USER_INPUT.
//
// The oracle is the client mutation id, not the message text: a steer and a
// start legitimately carry identical words when a client submits one
// composition twice, and each still owes its own single entry.
// TestSteerDrainedIntoARunningStartAppendsOneEntryPerMutation holds the case
// where both land under one turn.
func TestReattachedSteerAppendsOneEntryPerAcceptedMutation(t *testing.T) {
	t.Parallel()
	const (
		steerText = "carried across the daemon replacement"
		steerID   = "cm-reattach-steer"
		startID   = "cm-reattach-start"
		startText = "a different message that follows"
	)
	dir := t.TempDir()
	crashed := newServedQueuePersistSession(t, dir)
	id := crashed.ID()
	if err := crashed.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	// The steer is accepted and reserves its carrier turn.
	if _, err := crashed.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: steerID,
		Input:            []appwire.InputItem{{Type: "text", Text: steerText}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	carrier := crashed.clientMutations.Snapshot().PendingExecutions[steerID]
	if carrier.TurnID == "" || carrier.ExecutionState != "accepted" {
		t.Fatalf("steer pending = %#v, want an accepted steer holding a reserved carrier turn", carrier)
	}
	// The accepting daemon is replaced before the steer runs.
	crashed.Close()

	// The replacement attaches and rebuilds the durable steering, then carries
	// the steer on a turn of its own.
	restored := restoreWithScriptedModel(t, dir, id)
	if !restored.hasPendingUserSteering() {
		t.Fatal("the steer did not survive the daemon replacement; nothing downstream can deliver it")
	}
	_, ran, err := restored.ProcessPendingUserInput(t.Context(), nil)
	if err != nil {
		t.Fatalf("carrier input: ran=%v err=%v", ran, err)
	}
	if !ran {
		t.Fatal("the replacement ran no carrier turn, so the counts below would only prove that nothing was appended")
	}
	// The carrier delivers the steer as STEERING and nothing else. A duplicate of
	// the shape this test exists for is the same message appended a second time
	// as an untagged USER_INPUT, which the per-mutation counts below cannot see:
	// its mutation id matches neither claimed mutation.
	if got := countEntriesOfKind(t, restored, schema.TurnUserInput); got != 0 {
		t.Fatalf("after the carrier ran, USER_INPUT entries = %d, want 0: the carrier delivers the steer as STEERING, and any second entry carrying it is the duplicate", got)
	}

	// A fresh turn/start follows the carrier.
	if _, err := restored.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: startID,
		Input:            []appwire.InputItem{{Type: "text", Text: startText}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	if _, _, err := restored.ProcessClientMutationStart(t.Context(), nil); err != nil {
		t.Fatalf("client mutation start: %v", err)
	}

	assertOneEntryPerMutation(t, restored, steerID, schema.TurnSteering, steerText)
	assertOneEntryPerMutation(t, restored, startID, schema.TurnUserInput, startText)
	// The start's own entry is the one USER_INPUT now, so the zero above is about
	// the carrier and not about silencing the start.
	if got := countEntriesOfKind(t, restored, schema.TurnUserInput); got != 1 {
		t.Fatalf("after the start ran, USER_INPUT entries = %d, want 1: the start records its own entry, so the carrier's zero cannot come from USER_INPUT being broken", got)
	}

	// An incorporated steer is only a duplicate if it is appended again. Drive
	// both ways: another wake in this process, and another replacement.
	if _, _, err := restored.ProcessPendingUserInput(t.Context(), nil); err != nil {
		t.Fatalf("second wake over an incorporated steer: %v", err)
	}
	restored.Close()
	again := restoreWithScriptedModel(t, dir, id)
	if _, _, err := again.ProcessPendingUserInput(t.Context(), nil); err != nil {
		t.Fatalf("wake after a second replacement: %v", err)
	}
	assertOneEntryPerMutation(t, again, steerID, schema.TurnSteering, steerText)
}

// TestSteerDrainedIntoARunningStartAppendsOneEntryPerMutation covers a steer
// and a turn/start carrying the same words landing under ONE running turn.
//
// The steer is accepted behind the start and left pending, then the start claims
// and runs a turn that drains the pending steering into itself. Both entries
// then carry the start's turn id, and the steering entry's OwningTurnID names
// that same turn. A dedup scoped to one owning turn has to drop the second
// entry here, and that is a bug: the steer and the start are two accepted
// mutations, and identical text does not make them one.
//
// This is why scanning the transcript for repeated text is not the fix: it
// discards a genuine second mutation. The count that matters is per mutation
// id, which is what this test asserts.
func TestSteerDrainedIntoARunningStartAppendsOneEntryPerMutation(t *testing.T) {
	t.Parallel()
	const (
		shared  = "the same words submitted twice"
		steerID = "cm-same-text-steer"
		startID = "cm-same-text-start"
	)
	s := newServedMutationSession(t)
	if _, err := s.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: startID,
		Input:            []appwire.InputItem{{Type: "text", Text: shared}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	// The steer stays pending: nothing drains it until the start's own turn does.
	if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: steerID,
		Input:            []appwire.InputItem{{Type: "text", Text: shared}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	if _, _, err := s.ProcessClientMutationStart(t.Context(), nil); err != nil {
		t.Fatalf("client mutation start: %v", err)
	}
	steering := assertOneEntryPerMutation(t, s, steerID, schema.TurnSteering, shared)
	start := assertOneEntryPerMutation(t, s, startID, schema.TurnUserInput, shared)
	// The fixture only covers a same-turn dedup if the steer really landed in the
	// start's turn: the steering entry's owner is the turn the start recorded its
	// own USER_INPUT under. Without this, the two entries could sit in different
	// turns and a dedup scoped to one owning turn would go unnoticed.
	if start.TurnID == "" {
		t.Fatal("the start's entry carries no turn id, so the fixture cannot show where the steer landed")
	}
	if steering.OwningTurnID != start.TurnID {
		t.Fatalf("the steering entry is owned by turn %q, want the start's turn %q: the steer has to be drained into the start's own turn, not delivered on a carrier of its own", steering.OwningTurnID, start.TurnID)
	}
}

// countEntriesOfKind counts transcript entries of kind, across every mutation.
func countEntriesOfKind(t *testing.T, s *Session, kind schema.TurnKind) int {
	t.Helper()
	n := 0
	for _, entry := range transcriptEntries(t, s) {
		if entry.Turn.Kind == kind {
			n++
		}
	}
	return n
}

// assertOneEntryPerMutation fails unless the transcript holds exactly one entry
// for clientMutationID, that entry's kind is want, and it carries wantText.
// wantText proves the id-to-text mapping; it is the caller's own sentinel, never
// production copy.
func assertOneEntryPerMutation(t *testing.T, s *Session, clientMutationID string, want schema.TurnKind, wantText string) schema.Turn {
	t.Helper()
	var matched []schema.Turn
	for _, entry := range transcriptEntries(t, s) {
		if entry.Turn.ClientMutationID == clientMutationID {
			matched = append(matched, entry.Turn)
		}
	}
	var kinds []string
	for _, turn := range matched {
		kinds = append(kinds, string(turn.Kind))
	}
	if len(matched) != 1 {
		t.Fatalf("transcript entries for client mutation %q = %d (%v), want exactly 1: one accepted mutation appends one entry", clientMutationID, len(matched), kinds)
	}
	if got := matched[0].Kind; got != want {
		t.Fatalf("client mutation %q appended a %q entry, want %q", clientMutationID, got, want)
	}
	if !strings.Contains(matched[0].Message.Text(), wantText) {
		t.Fatalf("the entry for client mutation %q does not carry the text it was accepted with", clientMutationID)
	}
	return matched[0]
}

func acceptMidRoundSteer(t *testing.T, sess *Session) {
	t.Helper()
	if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-mid-round",
		Input:            []appwire.InputItem{{Type: "text", Text: parkedSteerText}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
}

func stopWithPendingSteer(t *testing.T, sess *Session, turnID, stopID string) {
	t.Helper()
	if !sess.hasPendingUserSteering() {
		t.Fatal("the steer did not land as pending user steering; this test is not in the state it means to be")
	}

	cancels := 0
	response, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: stopID,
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
}

// A long tool call leaves the steer pending until the next round boundary.
func parkMidRoundSteer(t *testing.T, sess *Session, stopID string) {
	t.Helper()
	turnID := runningStartTurn(t, sess, "running-turn", "do the thing")
	acceptMidRoundSteer(t, sess)
	stopWithPendingSteer(t, sess, turnID, stopID)
}

// newServedQueuePersistSession returns a persisted queue session in dir with a
// running consumer, the starting state of the durable steering cases. Close is
// registered before the consumer starts so a failing caller setup still tears
// the session down; callers keep their defer Close for the established
// teardown order, and Close is idempotent.
func newServedQueuePersistSession(t *testing.T, dir string) *Session {
	t.Helper()
	sess := newQueuePersistTestSession(t, dir)
	t.Cleanup(sess.Close)
	serveSession(t, sess)
	return sess
}

// newParkedSteerSession returns a served persisted session whose mid-round
// steer was parked by a Stop.
func newParkedSteerSession(t *testing.T, stopID string) *Session {
	t.Helper()
	sess := newServedQueuePersistSession(t, t.TempDir())
	parkMidRoundSteer(t, sess, stopID)
	return sess
}

func countPendingInputWakes(sess *Session) func() int32 {
	var wakes atomic.Int32
	sess.SetPendingUserInputWakeFunc(func() { wakes.Add(1) })
	return wakes.Load
}

// countSessionNotifies installs a notify callback and returns its call count.
func countSessionNotifies(s *Session) func() int32 {
	var notifies atomic.Int32
	s.SetNotifyFunc(func() { notifies.Add(1) })
	return notifies.Load
}

// Stop parks an uninjected steer in place with its causal provenance intact.
// It must not restart the session until the user asks for something to run.
func TestStopParksPendingUserSteering(t *testing.T) {
	t.Parallel()
	sess := newParkedSteerSession(t, "stop-over-pending-steering")
	defer sess.Close()

	// The pending-user-input wake is what would restart the session to deliver
	// the steer. Install it AFTER the Stop so the count reflects only post-Stop
	// wakes: at install time the steer is pending and the gate is set, so a
	// wake that respects the gate fires zero times here.
	wakeCount := countPendingInputWakes(sess)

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
	if wakes := wakeCount(); wakes != 0 {
		t.Fatalf("wakeForPendingSteering fired %d time(s) while SteeringHeld is set; the parked steer restarts the session", wakes)
	}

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
	sess := newParkedSteerSession(t, "stop-over-pending-steering")
	defer sess.Close()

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
	wakeCount := countPendingInputWakes(sess)
	sess.wakeForPendingSteering()
	if wakeCount() == 0 {
		t.Fatal("wakeForPendingSteering did not fire after SteeringHeld was cleared; the parked steer is never delivered")
	}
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
	sess := newParkedSteerSession(t, "stop-over-pending-steering")
	defer sess.Close()
	wakeCount := countPendingInputWakes(sess)

	// This is the call site the guard protects: the interrupt's tail calls it
	// unconditionally, and so does every steer/drain/promote path. With the guard
	// in place it no-ops while held; without the guard it fires and the parked
	// steer restarts the session.
	sess.wakeForPendingSteering()

	if wakes := wakeCount(); wakes != 0 {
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
	sess := newParkedSteerSession(t, "stop-over-pending-steering")
	defer sess.Close()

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
	sess := newServedQueuePersistSession(t, t.TempDir())
	defer sess.Close()

	turnID := runningStartTurn(t, sess, "running-turn", "do the thing")
	if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-one",
		Input:            []appwire.InputItem{{Type: "text", Text: "first redirect"}},
	}); err != nil {
		t.Fatalf("first steer: %v", err)
	}
	stopWithPendingSteer(t, sess, turnID, "stop-over-steering")
	if !sess.clientMutations.Committed().QueueHeld {
		t.Fatal("precondition: Stop did not park the queue")
	}

	wakeCount := countPendingInputWakes(sess)
	// Installing the wake while both holds are set must not fire: a parked
	// rail waits on the user, not on the daemon.
	if wakes := wakeCount(); wakes != 0 {
		t.Fatalf("installing the pending-input wake fired %d time(s) while the Stop's holds were set", wakes)
	}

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
	if wakeCount() == 0 {
		t.Fatal("the second steer did not wake the runnable steering; the user's re-engagement would sit undelivered")
	}
}

// TestDrainAsSteerReleasesTheParkedSteer is drainAsSteer's half of "sending
// again releases a held steer" (RCA clear-trigger list). The queued entry is
// added BEFORE the Stop so this test exercises drainAsSteer's own clear, not
// turn/queue's.
func TestDrainAsSteerReleasesTheParkedSteer(t *testing.T) {
	t.Parallel()
	sess := newServedQueuePersistSession(t, t.TempDir())
	defer sess.Close()

	turnID := runningStartTurn(t, sess, "running-turn", "do the thing")
	queueOneMutation(t, sess, "queued-behind", "and then this")
	acceptMidRoundSteer(t, sess)
	stopWithPendingSteer(t, sess, turnID, "stop-over-both")
	if !sess.clientMutations.Committed().QueueHeld {
		t.Fatal("precondition: Stop did not park the queue")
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
	sess := newServedQueuePersistSession(t, t.TempDir())
	defer sess.Close()

	turnID := runningStartTurn(t, sess, "running-turn", "do the thing")
	queueOneMutation(t, sess, "queued-behind", "and then this")
	acceptMidRoundSteer(t, sess)
	stopWithPendingSteer(t, sess, turnID, "stop-over-both")
	if !sess.clientMutations.Committed().QueueHeld {
		t.Fatal("precondition: Stop did not park the queue")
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
	sess := newServedQueuePersistSession(t, dir)
	id := sess.ID()

	parkMidRoundSteer(t, sess, "stop-over-steering")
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
	sess := newParkedSteerSession(t, "stop-over-steering")
	defer sess.Close()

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
	sess := newParkedSteerSession(t, "stop-over-steering")
	defer sess.Close()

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
	sess := newServedQueuePersistSession(t, t.TempDir())
	defer sess.Close()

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
	wakeCount := countPendingInputWakes(sess)

	if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-after-the-stop",
		Input:            []appwire.InputItem{{Type: "text", Text: "now do it this way instead"}},
	}); err != nil {
		t.Fatalf("steer after the Stop: %v", err)
	}

	if wakeCount() == 0 {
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
	sess := newServedQueuePersistSession(t, dir)
	id := sess.ID()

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
	sess := newServedQueuePersistSession(t, dir)
	id := sess.ID()

	runningStartTurn(t, sess, "running-turn", "do the thing")
	acceptMidRoundSteer(t, sess)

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
	sess := newServedQueuePersistSession(t, t.TempDir())
	defer sess.Close()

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
	// store at finalization: the Stop parks it (ReconcileSteering rule
	// 2). The hold names that steer -- it is not the hold naming nothing
	// that #710 forbids.
	snapshot := sess.clientMutations.Snapshot()
	if state := snapshot.PendingExecutions["steer-with-no-turn"].ExecutionState; state != "accepted" {
		t.Fatalf("the carrier's steer reads %q after the Stop, want accepted", state)
	}
	if !snapshot.SteeringHeld {
		t.Fatal("the Stop finalized without parking the steer the carrier never recorded: the next wake would deliver what the user just stopped")
	}
	if !slices.Contains(snapshot.SteeringOrder, "steer-with-no-turn") {
		t.Fatal("the hold names nothing: exactly the hold #710 forbids")
	}
}

// newNoticeSteerSession returns an adapter-backed served session with a steer
// parked by a Stop, ready for a notice turn.
func newNoticeSteerSession(t *testing.T, adapter llm.ProviderAdapter, queued ...string) *Session {
	t.Helper()
	s := newTestSessionForEnvctx(t, withAdapter(adapter))
	serveSessionWithMutationStore(t, s)
	steerThenStop(t, s, queued...)
	return s
}

// runNoticeTurn ends a background job and runs the wake its notice sends.
func runNoticeTurn(t *testing.T, s *Session) {
	t.Helper()
	enqueueCompletedJobNotification(t, s, "job_ended")
	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("ProcessInputKind(EntryNotification): %v", err)
	}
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
	s := newNoticeSteerSession(t, adapter)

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
	s := newNoticeSteerSession(t, adapter)

	runNoticeTurn(t, s)
	for range 3 {
		// The notice of a job no record names has nothing to deliver.
		s.enqueueJobNotification(delivery.JobNotification{JobID: "job_unknown", JobType: "shell", Status: "completed"})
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
			s = newNoticeSteerSession(t, adapter, "queued-before-stop")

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
	queued := s.inbox.SteeringSnapshot()
	for i := range queued {
		if queued[i].ClientMutationID == "steer-parked" {
			queued[i].Provenance = provenance.WithSessionMessage(nil, "local:other", "lineage")
		}
	}
	s.inbox.ReplaceSteering(queued)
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
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
		if err := s.autoSaveMeta(); err != nil {
			t.Errorf("save the metadata of the running turn: %v", err)
		}
		copyCrashImage(t, s.stateDir, crashed)
		return agenttest.FinalResponse("read the notice")
	})
	s = newNoticeSteerSession(t, adapter)
	runNoticeTurn(t, s)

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
