package agent

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appprojector"
	"primeradiant.com/evener/llm"
)

func TestClientMutation_QueueClaimAndTranscriptIncorporationRetainsRunnableIdentity(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	params := appwire.TurnQueueParams{
		ClientMutationID: "queue-claim",
		Input:            []appwire.InputItem{{Type: "text", Text: "run me"}},
	}
	response, err := sess.AcceptClientMutationQueue(params)
	if err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}

	queued := sess.popQueueHead()
	if queued.ClientMutationID != params.ClientMutationID || queued.StableTurnID == "" {
		t.Fatalf("claimed identity = (%q,%q)", queued.ClientMutationID, queued.StableTurnID)
	}
	claimed := sess.clientMutations.Snapshot()
	if claimed.QueueRevision != 2 || claimed.PendingExecutions[params.ClientMutationID].ExecutionState != "claimed" {
		t.Fatalf("claimed snapshot: revision=%d pending=%#v", claimed.QueueRevision, claimed.PendingExecutions[params.ClientMutationID])
	}
	if response.Receipt.QueueEntryIDs[0] != queued.ID {
		t.Fatalf("claimed queue ID = %q, receipt = %#v", queued.ID, response.Receipt.QueueEntryIDs)
	}

	ctx := withQueuedClientMutation(context.Background(), queued)
	if err := sess.acceptUserInput(ctx, queued.Text, queued.Images, nil, false); err != nil {
		t.Fatalf("acceptUserInput: %v", err)
	}
	incorporated := sess.clientMutations.Snapshot()
	pending, ok := incorporated.PendingExecutions[params.ClientMutationID]
	if !ok || pending.ExecutionState != "incorporated" || pending.TurnID != queued.StableTurnID {
		t.Fatalf("incorporated pending execution = %#v, ok=%v", pending, ok)
	}
	record := incorporated.Journal[params.ClientMutationID]
	if record.OperationState != mutationstore.OperationApplied || record.ExecutionState != "incorporated" {
		t.Fatalf("incorporated record = (%q,%q), want applied/incorporated", record.OperationState, record.ExecutionState)
	}
	last := sess.history[len(sess.history)-1]
	if last.ClientMutationID != params.ClientMutationID || last.StableTurnID != queued.StableTurnID {
		t.Fatalf("transcript identity = (%q,%q)", last.ClientMutationID, last.StableTurnID)
	}
	assertUserInputEventIdentity(t, sess, params.ClientMutationID, queued.StableTurnID)
}

func TestClientMutation_QueuePushAndReadNameEachSender(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	if err := sess.Enqueue(context.Background(), "human input"); err != nil {
		t.Fatal(err)
	}
	manager := schema.SessionActor{Kind: "manager", ManagerRef: "local:manager"}
	evs, stop := captureEvents(sess)
	_, err := sess.AcceptClientMutationQueueAs(appwire.TurnQueueParams{
		ClientMutationID: "manager-input",
		Input:            []appwire.InputItem{{Type: "text", Text: "manager input"}},
	}, manager)
	stop()
	if err != nil {
		t.Fatal(err)
	}
	want := []appwire.SessionActor{{Kind: "human"}, admission.WireActor(manager)}
	projector := appprojector.NewAppEventProjector(sess.ID(), "local:"+sess.ID())
	var pushed appwire.QueueState
	for _, ev := range *evs {
		if ev.Kind == events.EventQueueChanged {
			pushed = projector.Project(ev)[0].Params.(appwire.ThreadQueueChangedParams).Queue
		}
	}
	queue, _ := sess.ClientMutationProjection()
	if !slices.Equal(pushed.Actors, want) || !slices.Equal(queue.Actors, want) {
		t.Fatalf("queue actors: push=%v read=%v, want %v", pushed.Actors, queue.Actors, want)
	}
}

// TestClientMutation_QueueReplayStaysPendingWhileClaimed pins the contract for
// the window between claim and transcript incorporation: popQueueHead makes
// the input durable and claimed, but no transcript item exists for it yet, so
// nothing a client can read may describe it as visible. A retry of the same
// client mutation ID inside that window must still see `pending` -- only
// markClaimedUserTranscriptIncorporated (which runs after the durable
// transcript append) may advance it to `reflected`. Reporting `reflected` here
// would tell the browser its optimistic copy is safe to drop
// (mutationOutboxIndexedDB.ts:172 retains only on "pending") while nothing had
// replaced it.
func TestClientMutation_QueueReplayStaysPendingWhileClaimed(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	params := appwire.TurnQueueParams{
		ClientMutationID: "queue-claimed-reflection",
		Input:            []appwire.InputItem{{Type: "text", Text: "run me"}},
	}
	author := schema.SessionActor{Kind: "manager", ManagerRef: "local:manager"}
	if _, err := sess.AcceptClientMutationQueueAs(params, author); err != nil {
		t.Fatalf("AcceptClientMutationQueueAs: %v", err)
	}
	claimed := sess.popQueueHead()
	if claimed.ClientMutationID != params.ClientMutationID {
		t.Fatalf("claimed mutation ID = %q, want %q", claimed.ClientMutationID, params.ClientMutationID)
	}
	_, pending := sess.ClientMutationProjection()
	if len(pending) != 1 || pending[0].Actor != admission.WireActor(author) {
		t.Fatalf("claimed pending input = %+v, want author %+v", pending, author)
	}

	replayed, err := sess.AcceptClientMutationQueue(params)
	if err != nil {
		t.Fatalf("replay claimed queue mutation: %v", err)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed ||
		replayed.Receipt.ProjectionState != appwire.MutationProjectionPending {
		t.Fatalf("claimed replay receipt = %#v, want replayed/pending", replayed.Receipt)
	}
	snapshot := sess.clientMutations.Snapshot()
	if got := snapshot.PendingExecutions[params.ClientMutationID].ProjectionState; got != appwire.MutationProjectionPending {
		t.Fatalf("claimed pending projection = %q, want pending", got)
	}
}

func TestClientMutation_CompletedQueueReplayStaysReflectedByTranscript(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	params := appwire.TurnQueueParams{
		ClientMutationID: "queue-terminal-reflection",
		Input:            []appwire.InputItem{{Type: "text", Text: "complete me"}},
	}
	if _, err := sess.AcceptClientMutationQueue(params); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	queued := sess.popQueueHead()
	if err := sess.acceptUserInput(withQueuedClientMutation(context.Background(), queued), queued.Text, nil, nil, false); err != nil {
		t.Fatalf("acceptUserInput: %v", err)
	}
	if err := sess.completeClientMutationTurn(params.ClientMutationID); err != nil {
		t.Fatalf("completeClientMutationTurn: %v", err)
	}

	snapshot := sess.clientMutations.Snapshot()
	record := snapshot.Journal[params.ClientMutationID]
	if record.OperationState != mutationstore.OperationTerminal ||
		record.ExecutionState != "terminal" ||
		record.ProjectionState != appwire.MutationProjectionReflected ||
		len(record.Payload) != 0 {
		t.Fatalf("completed queue record = %#v, want compact terminal reflected tombstone", record)
	}
	if _, ok := snapshot.PendingExecutions[params.ClientMutationID]; ok {
		t.Fatal("completed queue mutation remained pending")
	}
	replayed, err := sess.AcceptClientMutationQueue(params)
	if err != nil {
		t.Fatalf("replay completed queue mutation: %v", err)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed ||
		replayed.Receipt.ProjectionState != appwire.MutationProjectionReflected {
		t.Fatalf("completed queue replay = %#v, want replayed/reflected", replayed.Receipt)
	}
}

func TestClientMutation_QueueAppendFailureReturnsSameIdentityRunnable(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	params := appwire.TurnQueueParams{
		ClientMutationID: "queue-append-failure",
		Input:            []appwire.InputItem{{Type: "text", Text: "retry me"}},
	}
	if _, err := sess.AcceptClientMutationQueue(params); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	queued := sess.popQueueHead()
	sess.clientMutationTranscriptAppend = func(schema.Turn) error {
		return errors.New("injected transcript append failure")
	}

	ctx := withQueuedClientMutation(context.Background(), queued)
	if err := sess.acceptUserInput(ctx, queued.Text, queued.Images, nil, false); err == nil {
		t.Fatal("acceptUserInput unexpectedly succeeded")
	}
	snapshot := sess.clientMutations.Snapshot()
	if len(snapshot.InputQueue) != 1 || snapshot.InputQueue[0].ClientMutationID != queued.ClientMutationID ||
		snapshot.InputQueue[0].ID != queued.ID {
		t.Fatalf("runnable queue identity = %#v, want original", snapshot.InputQueue)
	}
	if snapshot.Journal[queued.ClientMutationID].StableTurnID != queued.StableTurnID {
		t.Fatalf("stable turn changed after append failure: %q -> %q", queued.StableTurnID, snapshot.Journal[queued.ClientMutationID].StableTurnID)
	}
	if snapshot.QueueRevision != 3 {
		t.Fatalf("queue revision = %d, want enqueue+claim+return = 3", snapshot.QueueRevision)
	}
	// pushQueueHead moves this mutation BACKWARD to queued state -- no
	// transcript item describes it, so a retry inside this window must still
	// see pending, the same contract as a fresh claim.
	if got := snapshot.Journal[queued.ClientMutationID].ProjectionState; got != appwire.MutationProjectionPending {
		t.Fatalf("returned-to-queue projection state = %q, want pending", got)
	}
}

func TestClientMutation_QueueRecoveryUsesFullTranscriptIdentityAfterCompaction(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	params := appwire.TurnQueueParams{
		ClientMutationID: "queue-compacted-identity",
		Input:            []appwire.InputItem{{Type: "text", Text: "already appended"}},
	}
	if _, err := sess.AcceptClientMutationQueue(params); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	queued := sess.popQueueHead()
	sess.history = []schema.Turn{schema.NewTurn(schema.TurnSummary, llm.Assistant("compacted context"))}
	sess.restoredClientMutationTurns = map[string]string{
		queued.ClientMutationID: queued.StableTurnID,
	}

	sess.restoreDurableClientMutationQueues()
	snapshot := sess.clientMutations.Snapshot()
	pending := snapshot.PendingExecutions[queued.ClientMutationID]
	if pending.ExecutionState != "incorporated" || pending.TurnID != queued.StableTurnID {
		t.Fatalf("full-transcript recovery identity = %#v", pending)
	}
	if len(snapshot.InputQueue) != 0 {
		t.Fatalf("compacted history caused duplicate requeue: %#v", snapshot.InputQueue)
	}
}

func TestClientMutation_QueueRestoreKeepsIncorporatedTurnWithoutDuplicateInput(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	id := sess.ID()
	params := appwire.TurnQueueParams{
		ClientMutationID: "queue-incorporated-restore",
		Input:            []appwire.InputItem{{Type: "text", Text: "resume work"}},
	}
	if _, err := sess.AcceptClientMutationQueue(params); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	queued := sess.popQueueHead()
	if err := sess.acceptUserInput(withQueuedClientMutation(context.Background(), queued), queued.Text, nil, nil, false); err != nil {
		t.Fatalf("acceptUserInput: %v", err)
	}
	stableTurnID := queued.StableTurnID
	beforeRestart := sess.clientMutations.Snapshot()
	if got := beforeRestart.PendingExecutions[params.ClientMutationID].ProjectionState; got != appwire.MutationProjectionReflected {
		t.Fatalf("incorporated projection before restart = %q, want reflected", got)
	}
	sess.Close()

	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()
	snapshot := restored.clientMutations.Snapshot()
	pending, ok := snapshot.PendingExecutions[params.ClientMutationID]
	if !ok || pending.ExecutionState != "incorporated" || pending.TurnID != stableTurnID {
		t.Fatalf("restored runnable turn = %#v, ok=%v", pending, ok)
	}
	if pending.ProjectionState != appwire.MutationProjectionReflected {
		t.Fatalf("restored incorporated projection = %q, want reflected", pending.ProjectionState)
	}
	replayed, err := restored.AcceptClientMutationQueue(params)
	if err != nil {
		t.Fatalf("replay incorporated queue mutation: %v", err)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed ||
		replayed.Receipt.ProjectionState != appwire.MutationProjectionReflected {
		t.Fatalf("incorporated replay receipt = %#v, want replayed/reflected", replayed.Receipt)
	}
	if len(snapshot.InputQueue) != 0 {
		t.Fatalf("already-incorporated input was requeued: %#v", snapshot.InputQueue)
	}
	var matches int
	for _, turn := range restored.history {
		if turn.ClientMutationID == params.ClientMutationID {
			matches++
			if turn.StableTurnID != stableTurnID {
				t.Fatalf("restored stable turn = %q, want %q", turn.StableTurnID, stableTurnID)
			}
		}
	}
	if matches != 1 {
		t.Fatalf("restored transcript identity count = %d, want 1", matches)
	}
	resumed, ok, err := restored.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim restored incorporated queue turn: resumed=%#v ok=%v err=%v", resumed, ok, err)
	}
	if resumed.ClientMutationID != params.ClientMutationID ||
		resumed.StableTurnID != stableTurnID ||
		resumed.Text != "resume work" {
		t.Fatalf("restored queue lifecycle claim = %#v", resumed)
	}
	if err := restored.acceptUserInput(
		withQueuedClientMutation(context.Background(), resumed),
		resumed.Text,
		resumed.Images,
		nil,
		false,
	); err != nil {
		t.Fatalf("resume incorporated queue turn: %v", err)
	}
	var afterResume int
	for _, turn := range restored.history {
		if turn.ClientMutationID == params.ClientMutationID {
			afterResume++
		}
	}
	if afterResume != 1 {
		t.Fatalf("resumed incorporated queue duplicated transcript: count=%d", afterResume)
	}
}

// TestClientMutation_QueueClaimedWithoutTranscriptRestoresPendingOnRequeue is
// the crash-recovery counterpart to the test above: a queue entry claimed but
// never incorporated before the crash has no transcript item describing it,
// so restoreDurableClientMutationQueues must requeue it as pending -- the
// same not-yet-visible state a fresh queue entry starts in -- not reassert
// the reflected state that only a genuine transcript append earns.
func TestClientMutation_QueueClaimedWithoutTranscriptRestoresPendingOnRequeue(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	id := sess.ID()
	params := appwire.TurnQueueParams{
		ClientMutationID: "queue-claimed-recovery",
		Input:            []appwire.InputItem{{Type: "text", Text: "resume claimed queue"}},
	}
	if _, err := sess.AcceptClientMutationQueue(params); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	claimed := sess.popQueueHead()
	if claimed.ClientMutationID != params.ClientMutationID {
		t.Fatalf("popQueueHead claimed = %#v, want %q", claimed, params.ClientMutationID)
	}
	sess.Close()

	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()
	snapshot := restored.clientMutations.Snapshot()
	if len(snapshot.InputQueue) != 1 ||
		snapshot.InputQueue[0].ClientMutationID != params.ClientMutationID ||
		snapshot.InputQueue[0].ID != claimed.ID {
		t.Fatalf("restored requeued entry = %#v, want original claimed entry", snapshot.InputQueue)
	}
	if _, ok := snapshot.PendingExecutions[params.ClientMutationID]; ok {
		t.Fatal("restored requeued mutation remained runnable in PendingExecutions")
	}
	if got := snapshot.Journal[params.ClientMutationID].ProjectionState; got != appwire.MutationProjectionPending {
		t.Fatalf("restored requeued projection = %q, want pending", got)
	}
}

// TestClientMutation_QueueHeadReclaimAfterReturnStaysPending pins
// claimClientMutationStart's third reclaim path: a queue entry claimed once
// (earning a stable turn ID that became the active turn), then returned to
// the head of the input queue without ever reaching transcript incorporation,
// still has no transcript item describing it when the active turn's owner
// reclaims it straight off the queue head. That reclaim must report pending,
// not reflected.
func TestClientMutation_QueueHeadReclaimAfterReturnStaysPending(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	params := appwire.TurnQueueParams{
		ClientMutationID: "queue-head-reclaim",
		Input:            []appwire.InputItem{{Type: "text", Text: "run me"}},
	}
	if _, err := sess.AcceptClientMutationQueue(params); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	claimed := sess.popQueueHead()
	if claimed.ClientMutationID != params.ClientMutationID {
		t.Fatalf("popQueueHead claimed = %#v, want %q", claimed, params.ClientMutationID)
	}
	// Return the claim to the queue head without incorporating it. The
	// journal record keeps the stable turn ID popQueueHead assigned, and
	// ActiveTurnID (never touched by pushQueueHead) still names that same
	// turn, so claimClientMutationStart's third loop -- not its first two --
	// is what reclaims this entry.
	if err := sess.pushQueueHead(claimed); err != nil {
		t.Fatal(err)
	}

	reclaimed, ok, err := sess.claimClientMutationStart()
	if err != nil || !ok || reclaimed.ClientMutationID != params.ClientMutationID {
		t.Fatalf("claimClientMutationStart reclaim: reclaimed=%#v ok=%v err=%v", reclaimed, ok, err)
	}

	snapshot := sess.clientMutations.Snapshot()
	if got := snapshot.Journal[params.ClientMutationID].ProjectionState; got != appwire.MutationProjectionPending {
		t.Fatalf("queue head reclaim record projection = %q, want pending", got)
	}
	if got := snapshot.PendingExecutions[params.ClientMutationID].ProjectionState; got != appwire.MutationProjectionPending {
		t.Fatalf("queue head reclaim pending projection = %q, want pending", got)
	}
}

// TestClientMutation_PushQueueHeadKeepsClaimedAuthor pins the other half of
// requeue attribution: a Manager-queued claim returned to the queue head must
// keep its author, because promotion (AcceptClientMutationPromoteQueuedAsSteer)
// reads the queue entry's actor. A requeue that rebuilt the entry without the
// author would let the Manager's message be promoted and delivered as human
// input.
func TestClientMutation_PushQueueHeadKeepsClaimedAuthor(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	manager := schema.SessionActor{Kind: "manager", ManagerRef: "local:manager"}
	params := appwire.TurnQueueParams{
		ClientMutationID: "requeue-author",
		Input:            []appwire.InputItem{{Type: "text", Text: "manager queued input"}},
	}
	if _, err := sess.AcceptClientMutationQueueAs(params, manager); err != nil {
		t.Fatalf("AcceptClientMutationQueueAs: %v", err)
	}
	claimed := sess.popQueueHead()
	if claimed.ClientMutationID != params.ClientMutationID {
		t.Fatalf("popQueueHead claimed = %#v, want %q", claimed, params.ClientMutationID)
	}
	if err := sess.pushQueueHead(claimed); err != nil {
		t.Fatal(err)
	}
	snapshot := sess.clientMutations.Snapshot()
	if len(snapshot.InputQueue) != 1 || snapshot.InputQueue[0].ClientMutationID != params.ClientMutationID {
		t.Fatalf("requeued queue = %#v, want the returned claim at the head", snapshot.InputQueue)
	}
	if got := snapshot.InputQueue[0].Actor; got != manager {
		t.Fatalf("requeued entry actor = %#v, want the manager author %#v", got, manager)
	}
}

func pushBackQueuedMutation(t *testing.T, sess *Session, id, text string) queuedInput {
	t.Helper()
	queueOneMutation(t, sess, id, text)
	claimed, refusal := sess.popQueueHeadRefusingPoison()
	if refusal != nil || claimed.ClientMutationID != id {
		t.Fatalf("setup: claimed = %#v refusal = %v", claimed, refusal)
	}
	if err := sess.pushQueueHead(claimed); err != nil {
		t.Fatalf("pushQueueHead: %v", err)
	}
	return claimed
}

func TestQueueHeadTurnIDRespectsInterruptFenceAndQueueHold(t *testing.T) {
	t.Parallel()

	t.Run("fenced queue head is neither runnable nor claimable", func(t *testing.T) {
		t.Parallel()
		sess := newQueuePersistTestSession(t, t.TempDir())
		defer sess.Close()

		claimed := pushBackQueuedMutation(t, sess, "queued-head-fenced", "waits behind stop fence")
		if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
			snapshot.InterruptFence = &mutationstore.InterruptFence{
				ClientMutationID: "stop-1",
				ExpectedTurnID:   claimed.StableTurnID,
			}
			return nil
		}); err != nil {
			t.Fatalf("set interrupt fence: %v", err)
		}

		if turnID, runnable := sess.runnableClientMutationStartTurnID(); runnable {
			t.Fatalf("runnableClientMutationStartTurnID = (%q, true), want false while InterruptFence is active", turnID)
		}
		snapshot := sess.clientMutations.Snapshot()
		if unfinishedInputRuns(&snapshot) {
			t.Fatal("unfinishedInputRuns = true, want false while InterruptFence is active")
		}
		got, ok, err := sess.claimClientMutationStart()
		if err != nil {
			t.Fatalf("claimClientMutationStart: %v", err)
		}
		if ok {
			t.Fatalf("claimClientMutationStart claimed %#v while InterruptFence is active", got)
		}
		after := sess.clientMutations.Snapshot()
		if len(after.InputQueue) != 1 || after.InputQueue[0].ClientMutationID != "queued-head-fenced" {
			t.Fatalf("InputQueue = %+v, want queued head preserved", after.InputQueue)
		}
		if after.ActiveTurnID != claimed.StableTurnID {
			t.Fatalf("ActiveTurnID = %q, want %q", after.ActiveTurnID, claimed.StableTurnID)
		}
	})

	t.Run("held queue head is neither runnable nor claimable nor persisted runnable", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		sess := newQueuePersistTestSession(t, dir)
		sessionID := sess.ID()

		pushBackQueuedMutation(t, sess, "queued-head-held", "parked by stop")
		if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
			snapshot.QueueHeld = true
			return nil
		}); err != nil {
			t.Fatalf("set QueueHeld: %v", err)
		}

		if turnID, runnable := sess.runnableClientMutationStartTurnID(); runnable {
			t.Fatalf("runnableClientMutationStartTurnID = (%q, true), want false while QueueHeld is true", turnID)
		}
		snapshot := sess.clientMutations.Snapshot()
		if unfinishedInputRuns(&snapshot) {
			t.Fatal("unfinishedInputRuns = true, want false while QueueHeld is true")
		}
		got, ok, err := sess.claimClientMutationStart()
		if err != nil {
			t.Fatalf("claimClientMutationStart: %v", err)
		}
		if ok {
			t.Fatalf("claimClientMutationStart claimed %#v while QueueHeld is true", got)
		}
		after := sess.clientMutations.Snapshot()
		if !after.QueueHeld {
			t.Fatal("QueueHeld cleared by refused claim")
		}
		if len(after.InputQueue) != 1 || after.InputQueue[0].ClientMutationID != "queued-head-held" {
			t.Fatalf("InputQueue = %+v, want queued head preserved", after.InputQueue)
		}
		sess.Close()

		unfinished, runs, err := ReadPersistedUnfinishedInput(t.Context(), dir, sessionID)
		if err != nil {
			t.Fatalf("ReadPersistedUnfinishedInput: %v", err)
		}
		if !slices.Equal(unfinished, []string{"queued-head-held"}) {
			t.Fatalf("ReadPersistedUnfinishedInput ids = %q, want [queued-head-held]", unfinished)
		}
		if runs {
			t.Fatal("ReadPersistedUnfinishedInput runs = true, want false while QueueHeld is true")
		}
	})

	t.Run("unfenced unheld queue head remains reclaimable", func(t *testing.T) {
		t.Parallel()
		sess := newQueuePersistTestSession(t, t.TempDir())
		defer sess.Close()

		claimed := pushBackQueuedMutation(t, sess, "queued-head-reclaimable", "resumes after crash")

		turnID, runnable := sess.runnableClientMutationStartTurnID()
		if !runnable || turnID != claimed.StableTurnID {
			t.Fatalf("runnableClientMutationStartTurnID = (%q, %v), want (%q, true)", turnID, runnable, claimed.StableTurnID)
		}
		snapshot := sess.clientMutations.Snapshot()
		if !unfinishedInputRuns(&snapshot) {
			t.Fatal("unfinishedInputRuns = false, want true for unfenced unheld queue head")
		}
		got, ok, err := sess.claimClientMutationStart()
		if err != nil || !ok {
			t.Fatalf("claimClientMutationStart: ok=%v err=%v", ok, err)
		}
		if got.ClientMutationID != "queued-head-reclaimable" || got.StableTurnID != claimed.StableTurnID {
			t.Fatalf("claimed = %#v, want (queued-head-reclaimable, %q)", got, claimed.StableTurnID)
		}
	})
}

// TestWithQueuedClientMutationAndExtraction covers withQueuedClientMutation
// and queuedClientMutationFromContext.
func TestWithQueuedClientMutationAndExtraction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	// No queued mutation in bare context.
	if got := queuedClientMutationFromContext(ctx); got.ClientMutationID != "" || got.StableTurnID != "" || got.QueueEntryID != "" {
		t.Fatalf("bare context: %+v, want zero", got)
	}
	// With a queued mutation.
	queued := queuedInput{
		ClientMutationID: "mut_1",
		StableTurnID:     "turn_1",
		ID:               "queue_1",
	}
	ctx = withQueuedClientMutation(ctx, queued)
	got := queuedClientMutationFromContext(ctx)
	if got.ClientMutationID != "mut_1" || got.StableTurnID != "turn_1" || got.QueueEntryID != "queue_1" {
		t.Fatalf("extracted: %+v, want mut_1/turn_1/queue_1", got)
	}
}

// These fixtures spell UTF-16 offsets independently of the queue serializers.
// The two /same atoms deliberately select different kinds in command-first order.
func mentionRecoveryInput() []appwire.InputItem {
	return []appwire.InputItem{
		{Type: "text", Text: "/same /same", Mentions: []appwire.InputMention{
			{Kind: "command", Name: "same", Offset: 0},
			{Kind: "skill", Name: "same", Offset: 6},
		}},
		{Type: "image", MediaType: "image/png", Data: []byte{1, 2, 3}, Name: "first.png"},
		{Type: "text", Text: " 😀 /tail  ", Mentions: []appwire.InputMention{{Kind: "skill", Name: "tail", Offset: 4}}},
		{Type: "skill", Name: "same"},
		{Type: "skill", Name: "tail"},
		{Type: "command", Name: "same"},
	}
}

func mentionRecoveryWant() queuedInput {
	return queuedInput{
		Text:       "/same /same 😀 /tail  ",
		Images:     []ImageAttachment{{MediaType: "image/png", Data: []byte{1, 2, 3}, Name: "first.png"}},
		SkillNames: []string{"same", "tail"}, CommandNames: []string{"same"},
		Mentions: []appwire.InputMention{
			{Kind: "command", Name: "same", Offset: 0},
			{Kind: "skill", Name: "same", Offset: 6},
			{Kind: "skill", Name: "tail", Offset: 15},
		},
	}
}

func assertMentionRecoveryQueue(t *testing.T, s *Session, ids, mutationIDs []string, want []queuedInput) {
	t.Helper()
	queue, pending := s.ClientMutationProjection()
	if queue.Depth != len(want) || !reflect.DeepEqual(queue.IDs, ids) || !reflect.DeepEqual(queue.ClientMutationIDs, mutationIDs) {
		t.Fatalf("queue identities = %+v, want IDs %v and mutations %v", queue, ids, mutationIDs)
	}
	if len(queue.Texts) != len(want) || len(queue.SkillNames) != len(want) || len(queue.CommandNames) != len(want) || len(queue.Mentions) != len(want) {
		t.Fatalf("queue arrays not aligned: %+v", queue)
	}
	s.mu.Lock()
	runtime := s.inbox.QueueChangedData()
	s.mu.Unlock()
	if runtime.Depth != len(want) {
		t.Fatalf("runtime queue depth = %d, want %d", runtime.Depth, len(want))
	}
	for i, expected := range want {
		if queue.Texts[i] != expected.Text || !reflect.DeepEqual(queue.SkillNames[i], expected.SkillNames) || !reflect.DeepEqual(queue.CommandNames[i], expected.CommandNames) {
			t.Errorf("queue content[%d] = %+v, want %+v", i, queue, expected)
		}
		if !reflect.DeepEqual(queue.Mentions[i], expected.Mentions) {
			t.Errorf("queue mentions[%d] = %+v, want %+v", i, queue.Mentions[i], expected.Mentions)
		}
		if runtime.IDs[i] != ids[i] || runtime.Texts[i] != expected.Text || runtime.ImageCounts[i] != len(expected.Images) || !reflect.DeepEqual(runtime.SkillNames[i], expected.SkillNames) || !reflect.DeepEqual(runtime.CommandNames[i], expected.CommandNames) || !reflect.DeepEqual(runtime.Mentions[i], expected.Mentions) {
			t.Errorf("runtime queue[%d] = %+v, want %+v", i, runtime, expected)
		}
		var found bool
		for _, mutation := range pending {
			if mutation.ClientMutationID == mutationIDs[i] {
				found = true
				if mutation.ExecutionState != "accepted" || mutation.ProjectionState != appwire.MutationProjectionPending || !reflect.DeepEqual(mutation.QueueEntryIDs, []string{ids[i]}) {
					t.Errorf("queue pending mutation = %+v", mutation)
				}
				// Read the authoritative pending payload, not a copy from the runtime queue.
				projected := queuedInputFromClientMutation(mutationstore.QueueEntry{Input: mutation.Input})
				if projected.Text != expected.Text || !reflect.DeepEqual(projected.Images, expected.Images) || !reflect.DeepEqual(projected.SkillNames, expected.SkillNames) || !reflect.DeepEqual(projected.CommandNames, expected.CommandNames) || !reflect.DeepEqual(projected.Mentions, expected.Mentions) {
					t.Errorf("pending queue input[%d] = %+v, want %+v", i, projected, expected)
				}
			}
		}
		if !found {
			t.Errorf("queue mutation %q absent from authoritative pending projection", mutationIDs[i])
		}
	}
}

func assertMentionRecoveryQueueEvent(t *testing.T, captured []events.SessionEvent, want []queuedInput) {
	t.Helper()
	var latest *events.QueueChangedData
	for _, event := range captured {
		switch event.Kind {
		case events.EventQueueChanged:
			data, ok := event.Data.(events.QueueChangedData)
			if !ok {
				t.Fatalf("queue event payload = %T", event.Data)
			}
			latest = &data
		case events.EventError, events.EventWarning:
			t.Errorf("unexpected diagnostic: kind=%s data=%+v", event.Kind, event.Data)
		}
	}
	if latest == nil || latest.Depth != len(want) || len(latest.Mentions) != len(want) {
		t.Fatalf("latest queue event = %+v, want depth %d", latest, len(want))
	}
	for i, entry := range want {
		if latest.Texts[i] != entry.Text || !reflect.DeepEqual(latest.SkillNames[i], entry.SkillNames) || !reflect.DeepEqual(latest.CommandNames[i], entry.CommandNames) || !reflect.DeepEqual(latest.Mentions[i], entry.Mentions) {
			t.Errorf("queue event[%d] = %+v, want %+v", i, latest, entry)
		}
	}
}

func TestClientMutationMentionsClaimReturn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := newQueuePersistTestSession(t, dir)
	captured, stop := captureEvents(s)
	defer stop()
	id := s.ID()
	params := appwire.TurnQueueParams{ClientMutationID: "mentions-return", Input: mentionRecoveryInput()}
	accepted, err := s.AcceptClientMutationQueue(params)
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "mentions-fifo", Input: []appwire.InputItem{{Type: "text", Text: "FIFO_SENTINEL_318"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{accepted.Receipt.QueueEntryIDs[0], second.Receipt.QueueEntryIDs[0]}
	mutations := []string{"mentions-return", "mentions-fifo"}
	want := []queuedInput{mentionRecoveryWant(), {Text: "FIFO_SENTINEL_318"}}
	assertMentionRecoveryQueue(t, s, ids, mutations, want)
	claimed, err := s.popQueueHeadRefusingPoison()
	if err != nil || claimed.ClientMutationID != params.ClientMutationID {
		t.Fatalf("claim = %+v, err = %v", claimed, err)
	}
	if !reflect.DeepEqual(claimed.Mentions, want[0].Mentions) {
		t.Fatalf("claim mentions = %+v, want %+v", claimed.Mentions, want[0].Mentions)
	}
	// Exercise the queue's explicit push-back, not completion's raw-payload
	// return. The latter already preserves mentions and is guarded separately.
	if err := s.pushQueueHead(claimed); err != nil {
		t.Fatal(err)
	}
	assertMentionRecoveryQueue(t, s, ids, mutations, want)
	snapshot := s.clientMutations.Snapshot()
	if snapshot.QueueRevision != 4 || snapshot.AcceptedTurns != 0 || snapshot.Journal[params.ClientMutationID].StableTurnID != claimed.StableTurnID {
		t.Fatalf("claim return changed revision, budget or identity: %+v", snapshot)
	}
	stop()
	assertMentionRecoveryQueueEvent(t, *captured, want)
	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()
	assertMentionRecoveryQueue(t, restored, ids, mutations, want)
	replayed, err := restored.AcceptClientMutationQueue(params)
	if err != nil || replayed.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("queue replay = %+v, err = %v", replayed, err)
	}
	assertMentionRecoveryQueue(t, restored, ids, mutations, want)
}

func TestClientMutationMentionsClaimRefusal(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := newQueuePersistTestSession(t, dir)
	captured, stop := captureEvents(s)
	defer stop()
	id := s.ID()
	accepted, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "mentions-refusal", Input: mentionRecoveryInput(),
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := s.popQueueHeadRefusingPoison()
	if err != nil || claimed.ClientMutationID != "mentions-refusal" {
		t.Fatalf("claim = %+v, err = %v", claimed, err)
	}
	// Refuse the real user-input executor after a durable claim. Its failure
	// boundary returns the original payload through completeClientMutationTurn.
	if err := s.attachedTranscript().Close(); err != nil {
		t.Fatal(err)
	}
	_, err = s.ProcessInputKind(withQueuedClientMutation(t.Context(), claimed), claimed.Text, claimed.Images, EntryUserInput)
	if !errors.Is(err, transcript.ErrWriterClosed) || errors.Is(err, transcript.ErrWriterPoisoned) {
		t.Fatalf("claimed execution error = %T %v, want closed-writer refusal", err, err)
	}
	want := []queuedInput{mentionRecoveryWant()}
	assertMentionRecoveryQueue(t, s, accepted.Receipt.QueueEntryIDs, []string{"mentions-refusal"}, want)
	stop()
	assertMentionRecoveryQueueEvent(t, *captured, want)
	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()
	assertMentionRecoveryQueue(t, restored, accepted.Receipt.QueueEntryIDs, []string{"mentions-refusal"}, want)
}

func assertMentionRecoverySteering(t *testing.T, s *Session, mutationID, method, turnID string, input []appwire.InputItem, want SteeringEntry) {
	t.Helper()
	queue, pending := s.ClientMutationProjection()
	if queue.Depth != 0 || len(pending) != 1 {
		t.Fatalf("drained/promoted projection: queue=%+v pending=%+v", queue, pending)
	}
	mutation := pending[0]
	if mutation.ClientMutationID != mutationID || mutation.Method != method || mutation.TurnID != turnID || mutation.ExecutionState != "accepted" || mutation.ProjectionState != appwire.MutationProjectionPending {
		t.Errorf("pending steering identity = %+v", mutation)
	}
	if !reflect.DeepEqual(mutation.Input, input) {
		t.Errorf("authoritative steering input = %+v, want %+v", mutation.Input, input)
	}
	if got := s.SteeringQueueSnapshot(); !reflect.DeepEqual(got, []SteeringEntry{want}) {
		t.Errorf("runtime steering = %+v, want %+v", got, want)
	}
}

func TestClientMutationMentionsDrain(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := newQueuePersistTestSession(t, dir)
	captured, stop := captureEvents(s)
	defer stop()
	id := s.ID()
	inputs := [][]appwire.InputItem{
		mentionRecoveryInput(),
		// Normalization removes whitespace, but its image still travels FIFO.
		{{Type: "text", Text: " \t\n "}, {Type: "image", MediaType: "image/jpeg", Data: []byte{4}, Name: "blank.jpg"}},
		{
			{Type: "text", Text: "B😀 "},
			{Type: "text", Text: "/same /same ", Mentions: []appwire.InputMention{
				{Kind: "skill", Name: "same", Offset: 0}, {Kind: "command", Name: "same", Offset: 6},
			}},
			{Type: "skill", Name: "same"}, {Type: "command", Name: "same"},
		},
	}
	for i, mutationID := range []string{"mentions-drain-first", "mentions-drain-image", "mentions-drain-second"} {
		if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: mutationID, Input: inputs[i]}); err != nil {
			t.Fatal(err)
		}
	}
	params := appwire.TurnDrainAsSteerParams{
		ClientMutationID: "mentions-drain", ExpectedQueueRevision: 3,
		Input: []appwire.InputItem{
			{Type: "text", Text: " 🐈 "},
			{Type: "text", Text: "/extra ", Mentions: []appwire.InputMention{{Kind: "command", Name: "extra", Offset: 0}}},
			{Type: "image", MediaType: "image/png", Data: []byte{5, 6}, Name: "extra.png"},
			{Type: "command", Name: "extra"},
		},
	}
	accepted, err := s.AcceptClientMutationDrainAsSteer(params)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(accepted.Receipt.ConsumedClientMutationIDs, []string{"mentions-drain-first", "mentions-drain-image", "mentions-drain-second"}) {
		t.Fatalf("drain consumed = %+v", accepted.Receipt)
	}
	const text = "/same /same 😀 /tail  \n\nB😀 /same /same \n\n 🐈 /extra "
	// The first entry is 22 UTF-16 units, the second text entry is 16.
	// An image-only entry adds no separator. Extra input starts at 42.
	wantInput := []appwire.InputItem{
		{Type: "text", Text: text, Mentions: []appwire.InputMention{
			{Kind: "command", Name: "same", Offset: 0}, {Kind: "skill", Name: "same", Offset: 6},
			{Kind: "skill", Name: "tail", Offset: 15}, {Kind: "skill", Name: "same", Offset: 28},
			{Kind: "command", Name: "same", Offset: 34}, {Kind: "command", Name: "extra", Offset: 46},
		}},
		{Type: "image", MediaType: "image/png", Data: []byte{1, 2, 3}, Name: "first.png"},
		{Type: "image", MediaType: "image/jpeg", Data: []byte{4}, Name: "blank.jpg"},
		{Type: "image", MediaType: "image/png", Data: []byte{5, 6}, Name: "extra.png"},
		{Type: "skill", Name: "same"}, {Type: "skill", Name: "tail"}, {Type: "skill", Name: "same"},
		{Type: "command", Name: "same"}, {Type: "command", Name: "same"}, {Type: "command", Name: "extra"},
	}
	wantSteering := SteeringEntry{
		Text: text,
		Images: []ImageAttachment{
			{MediaType: "image/png", Data: []byte{1, 2, 3}, Name: "first.png"},
			{MediaType: "image/jpeg", Data: []byte{4}, Name: "blank.jpg"},
			{MediaType: "image/png", Data: []byte{5, 6}, Name: "extra.png"},
		},
		SkillNames: []string{"same", "tail", "same"}, CommandNames: []string{"same", "same", "extra"},
	}
	assertMentionRecoverySteering(t, s, params.ClientMutationID, mutationstore.MethodDrain, accepted.Receipt.TurnID, wantInput, wantSteering)
	stop()
	assertMentionRecoveryQueueEvent(t, *captured, nil)
	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()
	assertMentionRecoverySteering(t, restored, params.ClientMutationID, mutationstore.MethodDrain, accepted.Receipt.TurnID, wantInput, wantSteering)
	replayed, err := restored.AcceptClientMutationDrainAsSteer(params)
	if err != nil || replayed.Receipt.Disposition != appwire.MutationDispositionReplayed || replayed.Receipt.TurnID != accepted.Receipt.TurnID {
		t.Fatalf("drain replay = %+v, err = %v", replayed, err)
	}
	assertMentionRecoverySteering(t, restored, params.ClientMutationID, mutationstore.MethodDrain, accepted.Receipt.TurnID, wantInput, wantSteering)
}

func TestClientMutationMentionsDirectPromote(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := newQueuePersistTestSession(t, dir)
	captured, stop := captureEvents(s)
	defer stop()
	id := s.ID()
	input := mentionRecoveryInput()
	queued, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "mentions-promote-source", Input: input})
	if err != nil {
		t.Fatal(err)
	}
	assertMentionRecoveryQueue(t, s, queued.Receipt.QueueEntryIDs, []string{"mentions-promote-source"}, []queuedInput{mentionRecoveryWant()})
	params := appwire.TurnPromoteQueuedAsSteerParams{
		ClientMutationID: "mentions-promote", Index: 0, ExpectedEntryID: queued.Receipt.QueueEntryIDs[0],
	}
	accepted, err := s.AcceptClientMutationPromoteQueuedAsSteer(params)
	if err != nil {
		t.Fatal(err)
	}
	want := SteeringEntry{
		Text:       "/same /same 😀 /tail  ",
		Images:     []ImageAttachment{{MediaType: "image/png", Data: []byte{1, 2, 3}, Name: "first.png"}},
		SkillNames: []string{"same", "tail"}, CommandNames: []string{"same"},
	}
	// Direct promotion owns the raw, multi-text-item input, not a reserialization.
	assertMentionRecoverySteering(t, s, params.ClientMutationID, mutationstore.MethodPromote, accepted.Receipt.TurnID, input, want)
	stop()
	assertMentionRecoveryQueueEvent(t, *captured, nil)
	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()
	assertMentionRecoverySteering(t, restored, params.ClientMutationID, mutationstore.MethodPromote, accepted.Receipt.TurnID, input, want)
	replayed, err := restored.AcceptClientMutationPromoteQueuedAsSteer(params)
	if err != nil || replayed.Receipt.Disposition != appwire.MutationDispositionReplayed || replayed.Receipt.TurnID != accepted.Receipt.TurnID {
		t.Fatalf("promote replay = %+v, err = %v", replayed, err)
	}
	assertMentionRecoverySteering(t, restored, params.ClientMutationID, mutationstore.MethodPromote, accepted.Receipt.TurnID, input, want)
}
