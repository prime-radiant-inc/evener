package agent

import (
	"context"
	"errors"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/internal/turn"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// Kata t9kt: the steering-only carrier turn ran as an empty user turn and was
// never made runnable. Two defects, both properties of the four-line branch
// that used to close ProcessPendingUserInput: (1) routing the steering-only
// wake through acceptUserInput's full user-turn accounting meant a MaxTurns
// ceiling failed the carrier turn before injectDrainedSteering ever ran,
// stranding the Applied steering with nothing left to wake it; (2) onRunnable
// was only ever called on the queued-message branch, so the carrier turn
// never reserved or published a durable turn id, and the daemon never wired
// cancellation to it.
//
// These two tests pin the acceptance criteria named in the kata.

// TestSteeringOnlyCarrierDeliversAtMaxTurnsCeilingWithoutAnEmptyUserTurn is
// acceptance criterion 1: a steering-only wake at the MaxTurns ceiling still
// delivers its steering, and appends no empty user turn.
//
// Before the fix, ProcessPendingUserInput ran the steering-only branch as
// ProcessInputKind(ctx, "", nil, EntryUserInput), which went through
// acceptUserInput -- and acceptUserInput's MaxTurns check runs before its
// injectDrainedSteering call. At the ceiling, claimDirectClientMutationTurn
// returned budgetExhaustionError before the turn ever appended anything or
// drained the steer, leaving the Applied mutation pending forever.
func TestSteeringOnlyCarrierDeliversAtMaxTurnsCeilingWithoutAnEmptyUserTurn(t *testing.T) {
	t.Parallel()
	sess, adapter, _ := newBudgetSession(t, SessionConfig{MaxTurns: 1}, nil)
	sess.mu.Lock()
	sess.turns = 1 // already at the ceiling
	sess.mu.Unlock()
	if err := sess.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "cm-steer-at-ceiling",
		Input:            []appwire.InputItem{{Type: "text", Text: "steer at the ceiling"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	historyBefore := len(budgetHistory(sess))

	var reportedTurnID string
	_, ran, err := sess.ProcessPendingUserInput(context.Background(), func(turnID string) {
		reportedTurnID = turnID
	})
	if err != nil {
		t.Fatalf("ProcessPendingUserInput at the MaxTurns ceiling: %v", err)
	}
	if !ran {
		t.Fatal("ProcessPendingUserInput did not run; the steering was lost at the ceiling")
	}
	if reportedTurnID == "" {
		t.Fatal("onRunnable was never called; the daemon cannot publish or cancel this turn")
	}
	if sess.hasPendingSteering() {
		t.Fatal("steering is still pending after the carrier turn ran; it was accepted and never delivered")
	}

	history := budgetHistory(sess)
	for _, turn := range history[historyBefore:] {
		if turn.Kind == schema.TurnUserInput {
			t.Fatalf("the carrier turn appended an empty user turn: %+v", turn)
		}
	}
	if got := countBudgetSteering(history, "steer at the ceiling"); got != 1 {
		t.Fatalf("delivered steering count = %d, want 1", got)
	}

	sess.mu.Lock()
	turnsAfter := sess.turns
	sess.mu.Unlock()
	if turnsAfter != 1 {
		t.Fatalf("s.turns = %d after the carrier turn, want unchanged at 1 (notification-style accounting, not a user turn)", turnsAfter)
	}
	requests := adapter.Requests()
	if len(requests) != 1 {
		t.Fatalf("model requests = %d, want 1; the steering must actually reach the model", len(requests))
	}
	// The steering must be drained into history BEFORE the first LLM call of
	// the carrier turn (spec 2.5), not merely by the time the turn ends -- the
	// round loop's own post-tool-round drain (session_tool_round.go) would
	// eventually pick it up either way, which would pass this test for the
	// wrong reason if it only checked the transcript after the turn returned.
	if !requestHasExactUserMessage(requests[0], "steer at the ceiling") {
		t.Fatalf("first model request missing the steering message: %+v", requests[0].Messages)
	}
}

// TestSteeringOnlyCarrierInterruptCancelsTheModelRequestAndMatchesTurnAuthority
// is acceptance criterion 2: an interrupt during a steering-only carrier turn
// actually cancels the model request, and the projected turn id matches the
// mutation's authority.
//
// Before the fix, onRunnable was never called on the steering-only branch, so
// cmd/evener/serve.go never installed the daemon's cancellation callback for it
// -- an interrupt would return Applied without cancelling anything. This test
// drives a real in-flight model call (blockingAdapter) and a real
// InterruptClientMutation, and checks the id ProcessPendingUserInput reports
// is the same id the steer's own Applied receipt already promised the client.
func TestSteeringOnlyCarrierInterruptCancelsTheModelRequestAndMatchesTurnAuthority(t *testing.T) {
	t.Parallel()
	blocked := make(chan struct{})
	sess := newSession(t, withAdapter(&blockingAdapter{name: "openai", blocked: blocked}))
	if err := sess.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}

	steerResp, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "cm-steer-interrupt",
		Input:            []appwire.InputItem{{Type: "text", Text: "steer me"}},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	wantTurnID := steerResp.Receipt.TurnID
	if wantTurnID == "" {
		t.Fatal("the steer's own Applied receipt carried no turn id; this test cannot check authority")
	}

	turnCtx, cancelTurn := context.WithCancel(context.Background())
	defer cancelTurn()

	var reportedTurnID string
	done := make(chan error, 1)
	go func() {
		_, _, procErr := sess.ProcessPendingUserInput(turnCtx, func(turnID string) {
			reportedTurnID = turnID
		})
		done <- procErr
	}()

	<-blocked // the model call is genuinely in flight

	if reportedTurnID != wantTurnID {
		t.Fatalf("onRunnable reported turn %q, want the steer's own reserved turn %q -- the projected turn id does not match mutation authority", reportedTurnID, wantTurnID)
	}
	if got := sess.clientMutations.Snapshot().ActiveTurnID; got != wantTurnID {
		t.Fatalf("ActiveTurnID = %q while the carrier is running, want %q", got, wantTurnID)
	}

	cancels := 0
	var procErr error
	if _, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "interrupt-steering-carrier",
	}, func() {
		cancels++
		cancelTurn()
		procErr = <-done
	}); err != nil {
		t.Fatalf("InterruptClientMutation: %v", err)
	}
	if cancels != 1 {
		t.Fatalf("interrupt's cancelAndWait ran %d times, want 1 -- the model request was not actually cancelled", cancels)
	}
	if !errors.Is(procErr, context.Canceled) {
		t.Fatalf("ProcessPendingUserInput error after interrupt = %v, want context.Canceled", procErr)
	}
	if got := sess.clientMutations.Snapshot().InterruptFence; got != nil {
		t.Fatalf("interrupt fence left set: %#v", got)
	}
}

// TestSteeringOnlyCarrierHandsBackAClaimTheTurnNeverUsed is the obligation the
// claim takes on by publishing ActiveTurnID from OUTSIDE processOneInput:
// whatever happens next, the id comes back.
//
// processOneInput's own deferred releaseRunningTurnID covers the turn once it
// starts, but it is registered several early returns into the call --
// processInputKindWithProvenance refuses a closed session before it, and
// processOneInput checks its context for cancellation before it. A claim
// stranded on either of those is permanent rather than merely untidy: the
// pending steer that reserved the id still owns it, so forgetRunningTurnNoOneOwns
// (the load-time sweep for ids nobody will settle) deliberately leaves it
// alone, and nothing a person sends later runs -- across restarts, for the life
// of the session.
func TestSteeringOnlyCarrierHandsBackAClaimTheTurnNeverUsed(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		// arrange makes the wake fail before processOneInput registers its
		// release, and reports the context to wake with.
		arrange func(sess *Session) context.Context
	}{
		{
			name: "turn context already cancelled",
			arrange: func(*Session) context.Context {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx
			},
		},
		{
			name: "session closed",
			arrange: func(sess *Session) context.Context {
				sess.Close()
				return context.Background()
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess := newSession(t)
			if err := sess.ensureClientMutationStore(); err != nil {
				t.Fatalf("ensureClientMutationStore: %v", err)
			}
			if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
				ClientMutationID: "cm-steer-unused-claim",
				Input:            []appwire.InputItem{{Type: "text", Text: "steer"}},
			}); err != nil {
				t.Fatalf("AcceptClientMutationSteer: %v", err)
			}

			ctx := tc.arrange(sess)
			if _, _, err := sess.ProcessPendingUserInput(ctx, nil); err == nil {
				t.Fatal("the wake reported success; this case is meant to fail before the turn runs")
			}

			if got := sess.clientMutations.Snapshot().ActiveTurnID; got != "" {
				t.Fatalf("ActiveTurnID = %q after a wake whose turn never ran: the claim was never handed back, "+
					"and a pending steer owns it so nothing at load will clear it -- nothing sent later runs", got)
			}
		})
	}
}

// TestASteerWhoseWakeNeverRanDoesNotHoldUpTheNextMessage names the consequence
// the test above exists to prevent, on the one case where the session is still
// open enough to prove it: a stranded claim is not a bookkeeping wart, it is a
// session that can never start another turn.
func TestASteerWhoseWakeNeverRanDoesNotHoldUpTheNextMessage(t *testing.T) {
	t.Parallel()
	sess := newOrderTestSession(t, t.TempDir(), nil)
	if err := sess.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "cm-steer-then-start",
		Input:            []appwire.InputItem{{Type: "text", Text: "steer"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := sess.ProcessPendingUserInput(ctx, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("ProcessPendingUserInput on a cancelled context = %v, want context.Canceled", err)
	}

	startMutation(t, sess, "start")
	runServeProbes(t, sess)
	assertTurnsSaid(t, sess, []string{"steer"}, []string{"start"})
}

// Kata dz5j: steering queued against a turn that ends without communicate
// waits for the next user input.
//
// Neither of steering's two in-turn delivery paths covers a turn whose LAST
// round produces no tool calls at all: the communicate inbox
// (drainSteeringForCommunicate) requires the model to call the result tool,
// and injectDrainedSteering's post-tool-round site (injectPostToolSteering,
// session_tool_round.go) is only reached from the branch that handles a round
// WITH tool calls -- a bare-text round takes the len(calls)==0 branch
// (session_lifecycle.go) and, once the bare-text retry budget
// (turn.MaxBareTextRetries) is spent, the turn ends there without ever reaching
// either drain site.
//
// What this test settles is whether that gap actually strands the steering
// today, or whether it is already closed by wakeForPendingSteering's
// unconditional kick (agent/session_client_mutation_queue.go) -- added, per
// its own doc comment, for exactly this race ("a turn can pass its final
// steering drain and still own the turn id, so a steer arriving in that
// window would be skipped ... and then never looked at again"). The turn
// under test runs as a durable queued client mutation (turn/queue), so
// ActiveTurnID is genuinely held while the steer lands mid-turn -- the same
// shape the kata's own confirm recipe describes (a client mutation already
// told Applied, sitting behind a turn that is really running).
//
// If the wake fires and the redelivery lands, the kata's defect is already
// fixed at this commit and this test pins that; if not, it fails and names
// the gap precisely.
func TestSteeringArrivingMidTurnIsDeliveredByTheWakeAfterABareTextEnd(t *testing.T) {
	var sess *Session
	calls := 0
	var steerOnce sync.Once
	var steerErr error
	var steerStableTurnID string

	adapter := &agenttest.ScriptedAdapter{
		Provider: "openai",
		Responder: func(req llm.Request) llm.Response {
			calls++
			if calls == 1 {
				// Injected from inside the model call, mid-turn: the durable
				// queue claim already set ActiveTurnID (popQueueHead, before
				// ProcessInputKind ever ran), and this round has no tool call
				// of its own, so it is also strictly after this turn's only
				// possible in-turn drain point for THIS round.
				steerOnce.Do(func() {
					_, steerErr = sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
						ClientMutationID: "cm-steer-mid-turn",
						Input:            []appwire.InputItem{{Type: "text", Text: "steer mid turn"}},
					})
					steerStableTurnID = sess.clientMutations.Snapshot().PendingExecutions["cm-steer-mid-turn"].TurnID
				})
			}
			if calls <= turn.MaxBareTextRetries+1 {
				// Bare text, no tool calls, for the whole of the first turn:
				// it never calls the result tool and never has a tool round
				// of its own, so neither in-turn steering drain site is ever
				// reached, and the bare-text retry budget exhausts.
				return llm.Response{Message: llm.Assistant("thinking, no tool yet")}
			}
			// The redelivery turn (ProcessPendingUserInput's carrier): end
			// cleanly so the test can inspect what it delivered.
			return agenttest.CommunicateResponse(true, "done")
		},
	}
	client := llm.NewClient()
	client.Register(adapter)
	sess = newSession(t, withClient(client), withConfig(SessionConfig{
		StateDir: t.TempDir(),
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
		},
	}))
	if err := sess.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	queueOneMutation(t, sess, "cm-first-turn", "go")

	var wakeMu sync.Mutex
	wakes := 0
	sess.SetPendingUserInputWakeFunc(func() {
		wakeMu.Lock()
		wakes++
		wakeMu.Unlock()
	})
	// SetPendingUserInputWakeFunc fires an immediate catch-up wake at
	// registration when work is already pending (agent/session_client_mutation.go)
	// -- exactly right for its real purpose (a message that survived a crash
	// runs without waiting on something unrelated), but it means registering
	// AFTER queueOneMutation counts one wake that has nothing to do with the
	// steer this test is about. Reset here so the count below isolates the
	// steer's own contribution.
	wakeMu.Lock()
	wakes = 0
	wakeMu.Unlock()

	// The first turn: the durably queued message, claimed and run.
	if _, _, err := sess.ProcessPendingUserInput(context.Background(), nil); steerErr != nil {
		t.Fatalf("AcceptClientMutationSteer (from inside the model call): %v", steerErr)
	} else if !errors.Is(err, errBareTextWithoutResultTool) {
		t.Fatalf("first turn error = %v, want errBareTextWithoutResultTool -- this test only exercises the gap when the turn ends without a result-tool call", err)
	}

	// The premise: the turn's own delivery paths did not drain it, and it was
	// genuinely a running, durably-claimed turn while the steer landed. If
	// either fails, the test is not exercising the shape the kata describes.
	if got := sess.clientMutations.Snapshot().ActiveTurnID; got != "" {
		t.Fatalf("ActiveTurnID = %q after the first turn ended, want it released (this assertion runs after the turn returns, so it only confirms cleanup -- see the mid-turn check inside the adapter for the live claim)", got)
	}
	if !sess.hasPendingSteering() {
		t.Fatal("steering was already delivered by the turn itself; this test's premise (a turn that ends bare-text never drains it) does not hold")
	}

	wakeMu.Lock()
	gotWakes := wakes
	wakeMu.Unlock()
	if gotWakes == 0 {
		t.Fatal("accepting a steer mid-turn did not wake the pending-user-input path; nothing will ever redeliver it once the turn ends")
	}

	// This is the redelivery the wake is FOR: the daemon's serve loop reacts
	// to the wake by calling ProcessPendingUserInput (cmd/evener/serve.go). The
	// wake's own delivery through the guaranteed 1-slot channel is proven
	// independently by server/pending_user_input_wake_test.go; this call
	// exercises the agent-side half of the same contract.
	if _, ran, err := sess.ProcessPendingUserInput(context.Background(), nil); err != nil {
		t.Fatalf("ProcessPendingUserInput: %v", err)
	} else if !ran {
		t.Fatal("the wake's redelivery named no runnable work; the steering that arrived mid-turn is stranded until the user speaks again")
	}

	if sess.hasPendingSteering() {
		t.Fatal("steering is still pending after the redelivery ran")
	}
	if got := countBudgetSteering(budgetHistory(sess), "steer mid turn"); got != 1 {
		t.Fatalf("delivered steering count = %d, want 1", got)
	}

	data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(sess.stateDir, sess.id), "")
	if err != nil {
		t.Fatalf("read persisted transcript: %v", err)
	}
	var steering *schema.Turn
	for i := range data.Entries {
		if data.Entries[i].Turn.ClientMutationID == "cm-steer-mid-turn" {
			steering = &data.Entries[i].Turn
			break
		}
	}
	if steering == nil {
		t.Fatal("persisted transcript has no delivered steering turn")
	}
	if steering.StableTurnID != steerStableTurnID {
		t.Fatalf("steering StableTurnID = %q, want reserved mutation id %q", steering.StableTurnID, steerStableTurnID)
	}
	if steering.OwningTurnID != steerStableTurnID {
		t.Fatalf("carrier steering OwningTurnID = %q, want active carrier turn %q", steering.OwningTurnID, steerStableTurnID)
	}
}
