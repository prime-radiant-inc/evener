package agent

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// runningStartTurn accepts a turn/start, claims it, and incorporates its
// transcript, leaving the session in the state a turn that is actually running
// has: a durable ActiveTurnID and an incorporated pending execution that only
// completeClientMutationTurnWithState can settle.
func runningStartTurn(t *testing.T, sess *Session, clientMutationID, text string) string {
	t.Helper()
	started, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: clientMutationID,
		Input:            []appwire.InputItem{{Type: "text", Text: text}},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationStart(%q): %v", clientMutationID, err)
	}
	openAcceptedStart(t, sess)
	return started.Turn.ID
}

// openAcceptedStart claims the next accepted start and records its message.
func openAcceptedStart(t *testing.T, sess *Session) {
	t.Helper()
	claimed, ok, err := sess.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claimClientMutationStart: claimed=%#v ok=%v err=%v", claimed, ok, err)
	}
	if err := sess.acceptUserInput(
		withQueuedClientMutation(context.Background(), claimed),
		claimed.Text,
		claimed.Images,
		nil,
		false,
	); err != nil {
		t.Fatalf("incorporate start %q: %v", claimed.ClientMutationID, err)
	}
}

// TestInterruptStopsATurnItCannotName is Task 1's between-turn gap: the drain
// loop settled turn 1 (clearing the durable name) while a queued message keeps
// the session running, so no id any client holds names the turn that is over.
// Stop has to work anyway -- the user can see the session working.
func TestInterruptStopsATurnItCannotName(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()

	runningStartTurn(t, sess, "start-gap-turn-one", "first message")
	if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "queue-gap-follow-up",
		Input:            []appwire.InputItem{{Type: "text", Text: "second message"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	if err := sess.completeClientMutationTurn("start-gap-turn-one"); err != nil {
		t.Fatalf("completeClientMutationTurn: %v", err)
	}

	if got := sess.clientMutations.Snapshot().ActiveTurnID; got != "" {
		t.Fatalf("durable ActiveTurnID after the first turn settled = %q, want empty", got)
	}
	if got := sess.WireState(); got != string(SessionProcessing) {
		t.Fatalf("WireState in the gap = %q, want %q", got, SessionProcessing)
	}

	scopedCancels := 0
	response, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "interrupt-gap-session-scoped",
	}, func() { scopedCancels++ })
	if err != nil {
		t.Fatalf("interrupt in the gap: %v", err)
	}
	if scopedCancels != 1 {
		t.Fatalf("interrupt cancelled %d times, want 1", scopedCancels)
	}
	if response.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("interrupt disposition = %q, want applied", response.Receipt.Disposition)
	}
	snapshot := sess.clientMutations.Snapshot()
	if snapshot.InterruptFence != nil {
		t.Fatalf("interrupt left a fence: %#v", snapshot.InterruptFence)
	}
	record := snapshot.Journal["interrupt-gap-session-scoped"]
	if record.OperationState != mutationstore.OperationTerminal ||
		record.ExecutionState != "interrupted" {
		t.Fatalf("interrupt record = %#v", record)
	}
}

// TestInterruptFenceRecordsTheTurnItCancelled pins the half of the
// design that keeps admission.FinalizeInterrupt unchanged: the client does
// not supply a target, so the fence takes the id the durable store is holding
// and terminalizes exactly that turn's pending execution.
func TestInterruptFenceRecordsTheTurnItCancelled(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()

	turnID := runningStartTurn(t, sess, "start-named-turn", "running message")

	cancels := 0
	response, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "interrupt-named-session-scoped",
	}, func() { cancels++ })
	if err != nil {
		t.Fatalf("interrupt: %v", err)
	}
	if cancels != 1 {
		t.Fatalf("interrupt cancelled %d times, want 1", cancels)
	}
	if response.Receipt.TurnID != turnID {
		t.Fatalf("interrupt receipt turn = %q, want %q", response.Receipt.TurnID, turnID)
	}
	snapshot := sess.clientMutations.Snapshot()
	if snapshot.ActiveTurnID != "" || snapshot.InterruptFence != nil {
		t.Fatalf("post-interrupt state: active=%q fence=%#v", snapshot.ActiveTurnID, snapshot.InterruptFence)
	}
	target := snapshot.Journal["start-named-turn"]
	if target.OperationState != mutationstore.OperationTerminal || target.ExecutionState != "interrupted" {
		t.Fatalf("interrupted target record = %#v", target)
	}
	if _, pending := snapshot.PendingExecutions["start-named-turn"]; pending {
		t.Fatal("interrupted target remained a pending execution")
	}
}

// TestInterruptStopsAClaimedTurnBeforeTheSessionIsProcessing is kata vewa: the
// pre-turn window, which every turn passes through and in which Stop was
// refused.
//
// A turn/start is accepted and claimed -- the durable snapshot names the turn --
// and the daemon reports the thread active, so the composer draws a working
// session and offers Stop. The session itself has not entered SessionProcessing
// yet: it is still doing pre-turn work (slash-command expansion, which runs an
// inline shell span, is the widest instance). So WireState() reports a settled
// session, and a Stop pressed against a session the user can see working was
// rejected with "session is not processing".
//
// The precondition's own comment claimed it sampled "the fact the wire
// publishes as the thread's status". It did not: the daemon reports active off
// its own `processing` flag, which it holds across the whole of an input rather
// than only the model round, while this sampled the SESSION's state. The two
// disagree for the whole of pre-turn work.
//
// The rule this encodes: Stop is available whenever the session is not
// quiesced. A claimed turn is work in progress even before the model round
// starts, and cancelling it is exactly what the user asked for.
func TestInterruptStopsAClaimedTurnBeforeTheSessionIsProcessing(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()

	if _, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "start-claimed-not-yet-processing",
		Input:            []appwire.InputItem{{Type: "text", Text: "/park"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	claimed, ok, err := sess.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claimClientMutationStart: claimed=%#v ok=%v err=%v", claimed, ok, err)
	}

	// The window's two defining facts. Guarded so a change in either one turns
	// this into a visible premise failure rather than a silent pass.
	if got := sess.WireState(); got == string(SessionProcessing) {
		t.Fatalf("session WireState = %q: pre-turn work is over, so this test is no longer in the window it names", got)
	}
	claimedTurn := sess.clientMutations.Snapshot().ActiveTurnID
	if claimedTurn == "" {
		t.Fatal("no durable turn was claimed, so the daemon would not be publishing an active status here and there is nothing for Stop to cancel")
	}

	cancels := 0
	response, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "interrupt-claimed-not-yet-processing",
	}, func() { cancels++ })
	if err != nil {
		t.Fatalf("Stop during pre-turn work on claimed turn %s: %v", claimedTurn, err)
	}
	if cancels != 1 {
		t.Fatalf("Stop during pre-turn work cancelled %d times, want 1", cancels)
	}
	if response.Receipt.TurnID != claimedTurn {
		t.Fatalf("Stop receipt turn = %q, want the claimed turn %q", response.Receipt.TurnID, claimedTurn)
	}
}

// TestInterruptIsRefusedOnASettledSession keeps the escape hatch
// from being a blanket bypass: with nothing running there is nothing to stop,
// and an accepted interrupt would clear a turn identity out from under whatever
// claims it next.
func TestInterruptIsRefusedOnASettledSession(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()

	if got := sess.WireState(); got == string(SessionProcessing) {
		t.Fatalf("fresh session WireState = %q, want a settled state", got)
	}
	cancels := 0
	_, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "interrupt-settled-session-scoped",
	}, func() { cancels++ })
	if err == nil || !strings.Contains(err.Error(), "session is not processing") {
		t.Fatalf("interrupt on a settled session = %v, want session is not processing", err)
	}
	if cancels != 0 {
		t.Fatalf("refused interrupt cancelled %d times, want 0", cancels)
	}
	if fence := sess.clientMutations.Snapshot().InterruptFence; fence != nil {
		t.Fatalf("refused interrupt left a fence: %#v", fence)
	}
}

// TestInterruptRetryStopsNothingTwice is the property the rejected
// "just make expectedTurnId optional" shape could not hold. A retry of the same
// clientMutationId must replay the first interrupt's receipt, not cancel
// whatever turn happens to be running when the retry lands.
func TestInterruptRetryStopsNothingTwice(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()

	firstTurn := runningStartTurn(t, sess, "start-idempotence-one", "first message")
	interrupt := appwire.TurnInterruptParams{
		ClientMutationID: "interrupt-idempotence",
	}
	cancels := 0
	first, err := sess.InterruptClientMutation(context.Background(), interrupt, func() { cancels++ })
	if err != nil {
		t.Fatalf("first interrupt: %v", err)
	}
	if first.Receipt.TurnID != firstTurn {
		t.Fatalf("first interrupt receipt turn = %q, want %q", first.Receipt.TurnID, firstTurn)
	}

	secondTurn := runningStartTurn(t, sess, "start-idempotence-two", "second message")

	retry, err := sess.InterruptClientMutation(context.Background(), interrupt, func() { cancels++ })
	if err != nil {
		t.Fatalf("retried interrupt: %v", err)
	}
	if cancels != 1 {
		t.Fatalf("retried interrupt cancelled %d times, want 1", cancels)
	}
	if retry.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("retry disposition = %q, want replayed", retry.Receipt.Disposition)
	}
	if retry.Receipt.TurnID != firstTurn {
		t.Fatalf("retry receipt turn = %q, want the interrupted turn %q", retry.Receipt.TurnID, firstTurn)
	}
	snapshot := sess.clientMutations.Snapshot()
	if snapshot.ActiveTurnID != secondTurn {
		t.Fatalf("ActiveTurnID after the retry = %q, want the untouched second turn %q", snapshot.ActiveTurnID, secondTurn)
	}
	if snapshot.InterruptFence != nil {
		t.Fatalf("retry re-armed an interrupt fence: %#v", snapshot.InterruptFence)
	}
	survivor := snapshot.Journal["start-idempotence-two"]
	if survivor.OperationState == mutationstore.OperationTerminal {
		t.Fatalf("retry terminalized the second turn: %#v", survivor)
	}
}

// A mutation-named turn's interrupt marker is that turn's last record, so it
// must name the turn it cut short. The turn releases its durable name while it
// unwinds, before the outer loop appends the marker; without carrying the name
// across that release, activeTurnOwner answers for a turn that is already over
// and the marker is written with no owner.
func TestInterruptMarkerOfMutationNamedTurnCarriesTheTurn(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{})
	var once sync.Once
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	adapter := &agenttest.ScriptedAdapter{
		Provider: "openai",
		Responder: func(req llm.Request) llm.Response {
			once.Do(func() { close(entered) })
			<-ctx.Done()
			return llm.Response{Message: llm.Assistant("never")}
		},
	}
	client := llm.NewClient()
	client.Register(adapter)
	sess := newSession(t, withClient(client), withConfig(SessionConfig{
		StateDir: t.TempDir(),
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
		},
	}))
	defer sess.Close()
	drainSessionEvents(sess)
	if err := sess.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	queueOneMutation(t, sess, "cm-interrupt-marker", "interrupt me")

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _, _ = sess.ProcessPendingUserInput(ctx, nil)
	}()
	testwait.Receive(t, "the turn to reach the model", entered)
	cancel()
	testwait.Receive(t, "the interrupted turn to return", done)

	data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(sess.stateDir, sess.id), "")
	if err != nil {
		t.Fatalf("read transcript: %v", err)
	}
	owner := ""
	for _, entry := range data.Entries {
		if entry.Turn.Kind == schema.TurnUserInput {
			owner = entry.Turn.StableTurnID
		}
	}
	if owner == "" {
		t.Fatal("test setup: the turn wrote no named user input to belong to")
	}
	markers := 0
	for _, entry := range data.Entries {
		if entry.Turn.Kind != schema.TurnSteering || entry.Turn.SteeringKind != events.SteeringKindInterrupted {
			continue
		}
		markers++
		if entry.Turn.OwningTurnID != owner {
			t.Fatalf("the interrupt marker entry is owned by %q, want the turn it interrupted %q", entry.Turn.OwningTurnID, owner)
		}
	}
	if markers != 1 {
		t.Fatalf("interrupt markers in the transcript = %d, want 1", markers)
	}
}

// A Stop that finds no running turn is told apart from every other refused
// Stop, also when the journal replays the refusal.
func TestInterruptRefusalNamesTheMissingTurn(t *testing.T) {
	store, err := NewHeadlessClientMutationStore(t.TempDir(), identifier.MustNewSessionID(), HeadlessClientMutationConfig{})
	if err != nil {
		t.Fatal(err)
	}
	refusal := func(id string, err error) appwire.ErrorInfo {
		t.Helper()
		wire, ok := errors.AsType[appwire.WireError](err)
		data, _ := appwire.DecodedErrorData(wire.Data)
		if !ok || data.ClientMutationID != id || data.MutationOutcome != appwire.MutationOutcomeNotAccepted ||
			data.RetryDisposition != appwire.RetryDispositionNone {
			t.Fatalf("error = %#v, want %s refused", err, id)
		}
		return data.EvenerErrorInfo
	}
	info := func(id string, sample HeadlessInterruptSample) appwire.ErrorInfo {
		t.Helper()
		_, err := store.InterruptTurn(appwire.TurnInterruptParams{ClientMutationID: id}, sample)
		return refusal(id, err)
	}
	session := newQueuePersistTestSession(t, t.TempDir())
	defer session.Close()
	for range 2 {
		if got := info("idle", HeadlessInterruptSample{}); got != appwire.ErrorTurnNotRunning {
			t.Errorf("idle harness session: info = %s", got)
		}
		_, err := session.InterruptClientMutation(t.Context(), appwire.TurnInterruptParams{ClientMutationID: "idle"}, func() {
			t.Error("a Stop of an idle session canceled something")
		})
		if got := refusal("idle", err); got != appwire.ErrorTurnNotRunning {
			t.Errorf("idle session: info = %s", got)
		}
	}
	second := false
	_, err = store.InterruptTurn(appwire.TurnInterruptParams{ClientMutationID: "first"}, HeadlessInterruptSample{
		Running: true, SessionProcessing: true, ExecutionRunning: true, ExecutionTurnID: "turn",
		CancelAndWait: func() {
			second = true
			if got := info("second", HeadlessInterruptSample{Running: true}); got == appwire.ErrorTurnNotRunning {
				t.Errorf("Stop beside a pending one: info = %s", got)
			}
		},
	})
	if err != nil || !second {
		t.Fatalf("first Stop: %v, second sent: %v", err, second)
	}
}
