package agent

import (
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/events"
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
	acceptClientSteer(t, sess, "cm-steer-at-ceiling", "steer at the ceiling")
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
	steerResp := acceptClientSteer(t, sess, "cm-steer-interrupt", "steer me")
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
			acceptClientSteer(t, sess, "cm-steer-unused-claim", "steer")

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
	acceptClientSteer(t, sess, "cm-steer-then-start", "steer")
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

// acceptClientSteer ensures the session's client-mutation store and accepts a
// text steer under clientMutationID, the shared preamble of the carrier cases.
func acceptClientSteer(t *testing.T, sess *Session, clientMutationID, text string) appwire.TurnSteerResponse {
	t.Helper()
	if err := sess.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	response, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: clientMutationID,
		Input:            []appwire.InputItem{{Type: "text", Text: text}},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	return response
}

// Tests for steering provenance (issue #24): steering that originates from the
// human user (the steer button, or queued user input drained as steering) is
// marked Source="user" on the SteeringInjectedData event and persisted on the
// transcript turn, so UIs can render it as user speech rather than as a
// system-looking steering divider. Daemon/system nudges keep an empty Source.

func TestSteerFromUser_EmitsUserSourceAndPersists(t *testing.T) {
	t.Parallel()
	sess := newQueueSession(t, t.TempDir(), SessionConfig{})
	defer sess.Close()

	// One user-sent steering message (the steer button path) and one
	// daemon/system nudge, drained together at a turn boundary.
	sess.SteerFromUser("please focus on the tests")
	sess.Steer("<SYSTEM-REMINDER>system nudge</SYSTEM-REMINDER>")
	sess.injectDrainedSteering()

	sess.mu.Lock()
	turns := append([]schema.Turn{}, sess.history...)
	sess.mu.Unlock()
	if len(turns) != 2 {
		t.Fatalf("history turns = %d, want 2", len(turns))
	}
	for i, want := range []string{events.SteeringSourceUser, ""} {
		if turns[i].Kind != schema.TurnSteering {
			t.Fatalf("turn %d kind = %s, want STEERING", i, turns[i].Kind)
		}
		if turns[i].SteeringSource != want {
			t.Fatalf("turn %d SteeringSource = %q, want %q", i, turns[i].SteeringSource, want)
		}
	}

	// The source marker must survive transcript serialization (JSONL round
	// trip) so reload/hydration can render user steering as user speech.
	raw, err := json.Marshal(turns[0])
	if err != nil {
		t.Fatalf("marshal turn: %v", err)
	}
	var back schema.Turn
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("unmarshal turn: %v", err)
	}
	if back.SteeringSource != events.SteeringSourceUser {
		t.Fatalf("round-tripped SteeringSource = %q, want %q", back.SteeringSource, events.SteeringSourceUser)
	}

	sess.Close()

	var sources []string
	var texts []string
	for ev := range sess.Events() {
		if d, ok := ev.Data.(events.SteeringInjectedData); ok {
			sources = append(sources, d.Source)
			texts = append(texts, d.Text)
		}
	}
	if len(sources) != 2 {
		t.Fatalf("steering events = %d, want 2 (%v)", len(sources), texts)
	}
	if sources[0] != events.SteeringSourceUser || !strings.Contains(texts[0], "focus on the tests") {
		t.Fatalf("user steering event = {source:%q text:%q}, want source %q", sources[0], texts[0], events.SteeringSourceUser)
	}
	if sources[1] != "" || !strings.Contains(texts[1], "system nudge") {
		t.Fatalf("system steering event = {source:%q text:%q}, want empty source", sources[1], texts[1])
	}
}

func TestSteerFromUserWithImages_EmitsUserSource(t *testing.T) {
	t.Parallel()
	sess := newQueueSession(t, t.TempDir(), SessionConfig{})
	defer sess.Close()

	sess.SteerFromUserWithImages("look at this", []ImageAttachment{{
		MediaType: "image/png",
		Data:      sessionPngSig,
		Name:      "shot.png",
	}})
	sess.injectDrainedSteering()
	sess.Close()

	found := false
	for ev := range sess.Events() {
		if d, ok := ev.Data.(events.SteeringInjectedData); ok {
			found = true
			if d.Source != events.SteeringSourceUser {
				t.Fatalf("Source = %q, want %q", d.Source, events.SteeringSourceUser)
			}
			if len(d.Images) != 1 {
				t.Fatalf("Images = %d, want 1", len(d.Images))
			}
		}
	}
	if !found {
		t.Fatal("expected a STEERING_INJECTED event")
	}
}

// TestDrainAsSteer_MarksUserSource covers the queued-user-input path: text the
// user typed into the queue, force-drained into the in-flight turn as
// steering, is still user speech.
func TestDrainAsSteer_MarksUserSource(t *testing.T) {
	t.Parallel()
	s := &Session{state: SessionProcessing}
	if err := s.DrainAsSteerWithInput(context.Background(), "human queued text", nil); err != nil {
		t.Fatalf("DrainAsSteerWithInput: %v", err)
	}
	got := s.drainSteeringForTurn()
	if len(got) != 1 {
		t.Fatalf("drained = %d, want 1", len(got))
	}
	if got[0].Source != events.SteeringSourceUser {
		t.Fatalf("drained steering Source = %q, want %q", got[0].Source, events.SteeringSourceUser)
	}
}

// TestSystemSteeringPaths_KeepEmptySource pins the other queue entry points
// (internal Steer callers: task reminders, hook context, job notifications, …)
// to the empty system source so they keep the steering-divider rendering.
func TestSystemSteeringPaths_KeepEmptySource(t *testing.T) {
	t.Parallel()
	s := &Session{}
	s.Steer("system nudge")
	s.steerWithProvenance("watch nudge", nil, "")
	got := s.drainSteeringForTurn()
	if len(got) != 2 {
		t.Fatalf("drained = %d, want 2", len(got))
	}
	for i, msg := range got {
		if msg.Source != "" {
			t.Fatalf("entry %d Source = %q, want empty", i, msg.Source)
		}
	}
}

// Steering from every entry point lands in the queue, hook context is wrapped
// as a system reminder, empty hook text is dropped, and draining empties the
// pending state.
func TestSteeringEntryPointsQueueAndDrain(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	if s.hasPendingSteering() {
		t.Fatal("new session unexpectedly has pending steering")
	}
	s.Steer("plain")
	s.steerWithProvenance("provenance", queueWatchProvenance(), "")
	if !s.trySteerWithProvenanceAndNotify("notify", queueWatchProvenance(), "") {
		t.Fatal("open session rejected steering with notify")
	}
	s.deliverHookContext("")
	s.deliverHookContext("hook context")
	s.deliverHookUserMessage("")
	s.deliverHookUserMessage("hook warning")
	entries := s.drainSteering()
	if len(entries) != 4 {
		t.Fatalf("steering entries = %d, want 4 (plain, provenance, notify, hook context or message)", len(entries))
	}
	if got := wrapHookContext("hook context"); got == "hook context" || !strings.Contains(got, "hook context") {
		t.Fatalf("wrapped hook context = %q, want the text inside a wrapper", got)
	}
	if msg := (&Session{}).steeringMessageToLLM(entries[0]); msg.Role != llm.RoleUser {
		t.Fatalf("text steering role = %q, want user", msg.Role)
	}
	if s.hasPendingSteering() {
		t.Fatal("drained steering remains pending")
	}
}

// TestSteeringInjectedDataFromMessage covers steeringInjectedDataFromMessage.
func TestSteeringInjectedDataFromMessage(t *testing.T) {
	t.Parallel()
	msg := steeringMessage{
		Text:             "steer message",
		ClientMutationID: "mut_1",
		StableTurnID:     "turn_1",
		Source:           "user",
		Kind:             "agent_message",
	}
	data := steeringInjectedDataFromMessage(msg)
	if data.Text != "steer message" || data.ClientMutationID != "mut_1" ||
		data.StableTurnID != "turn_1" || data.Source != "user" || data.Kind != "agent_message" {
		t.Fatalf("data = %+v", data)
	}
	// With images.
	msg.Images = []ImageAttachment{{
		MediaType: "image/png",
		Data:      []byte("img"),
		Name:      "test.png",
	}}
	data = steeringInjectedDataFromMessage(msg)
	if len(data.Images) != 1 || data.Images[0].MediaType != "image/png" {
		t.Fatalf("images = %+v", data.Images)
	}
}

// Tests for steering Kind (system steering voice): the daemon names what it
// injected (events.SteeringKind*) at the queue-enqueue call site, and that
// name must travel through the steering queue, the emitted
// SteeringInjectedData event, and the persisted transcript turn so a reader
// gets a labeled steer instead of one guessed from the message's prose.

func TestSteerKindReachesTheInjectedEvent(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.steerKind("nudge", events.SteeringKindCompactNudge)
	msgs := s.drainSteeringForTurn()
	if len(msgs) != 1 {
		t.Fatalf("queued %d messages, want 1", len(msgs))
	}
	if msgs[0].Kind != events.SteeringKindCompactNudge {
		t.Errorf("queued Kind = %q, want %q", msgs[0].Kind, events.SteeringKindCompactNudge)
	}
	got := steeringInjectedDataFromMessage(msgs[0])
	if got.Kind != events.SteeringKindCompactNudge {
		t.Errorf("event Kind = %q, want %q", got.Kind, events.SteeringKindCompactNudge)
	}
}

func TestSteerLeavesKindEmpty(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.Steer("no kind here")
	msgs := s.drainSteeringForTurn()
	if len(msgs) != 1 {
		t.Fatalf("queued %d messages, want 1", len(msgs))
	}
	if msgs[0].Kind != "" {
		t.Errorf("queued Kind = %q, want empty", msgs[0].Kind)
	}
}

func TestConsumeSteeringMessagePersistsKindOnTheTurn(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.consumeSteeringMessage(steeringMessage{Text: "x", Kind: events.SteeringKindLoopDetected})
	last := s.history[len(s.history)-1]
	if last.SteeringKind != events.SteeringKindLoopDetected {
		t.Errorf("turn SteeringKind = %q, want %q", last.SteeringKind, events.SteeringKindLoopDetected)
	}
}

// Every kind in the enum must be produced by at least one non-test call site.
// This is the net that catches a kind going stale — the failure mode the
// deleted read-only classifier rule showed, where the UI kept a rule for a
// message the daemon had stopped sending and nothing noticed.
func TestEverySteeringKindHasAProducer(t *testing.T) {
	t.Parallel()
	files := agentSourceFiles(t)
	for _, kind := range events.AllSteeringKinds {
		constName := steeringKindConstName(kind)
		references := 0
		for _, file := range files {
			references += steeringKindReferenceCount(file, constName)
		}
		if references == 0 {
			t.Errorf("kind %q (events.%s) has no producer in agent/*.go", kind, constName)
		}
	}
}

func TestSteeringKindProducerReferencesRequireEventsSelector(t *testing.T) {
	t.Parallel()
	file, err := parser.ParseFile(token.NewFileSet(), "producer.go", []byte(`package agent

// events.SteeringKindTasksDone
var text = "SteeringKindTasksDone"
var bare = SteeringKindTasksDone
var _ = other.SteeringKindTasksDone
var _ = events.SteeringKindTasksDone
`), 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := steeringKindReferenceCount(file, "SteeringKindTasksDone"); got != 1 {
		t.Fatalf("steering kind reference count = %d, want 1", got)
	}
}

// steeringKindReferenceCount counts events.SteeringKind* selector references in
// parsed Go source; comments, string literals, and unrelated identifiers do not
// count as producer references.
func steeringKindReferenceCount(file *ast.File, constName string) (count int) {
	ast.Inspect(file, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != constName {
			return true
		}
		pkg, ok := sel.X.(*ast.Ident)
		if ok && pkg.Name == "events" {
			count++
		}
		return true
	})
	return count
}

// steeringKindConstName maps "tasks-done" to "SteeringKindTasksDone".
func steeringKindConstName(kind string) string {
	var out strings.Builder
	out.WriteString("SteeringKind")
	for part := range strings.SplitSeq(kind, "-") {
		if part == "" {
			continue
		}
		out.WriteString(strings.ToUpper(part[:1]))
		out.WriteString(part[1:])
	}
	return out.String()
}

// TestNoProducerPassesEmptySourceAndEmptyKindToTrySteerEnqueue is the
// producer-side counterpart to TestEverySteeringKindHasAProducer: that test
// catches a kind that stops being produced anywhere; this one catches a call
// site that never carried one in the first place. trySteerWithImagesAndProvenance
// (the provenance-carrying steer path) once hardcoded BOTH source and kind to
// "" on the way to trySteerEnqueue, so every steer that carried causal
// provenance rendered as a bare, unlabelled divider -- forever, not just on
// old transcripts, because nothing checked producer -> kind the way this does.
//
// An empty SOURCE alone is legitimate (steerKind's daemon-authored callers
// have no source and a real kind; see steeringKindConstName's sibling test
// above), so this only flags a call that carries NEITHER: no source AND no
// kind, the shape that renders unlabelled with no way to tell live or on
// reload.
func TestNoProducerPassesEmptySourceAndEmptyKindToTrySteerEnqueue(t *testing.T) {
	t.Parallel()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		path := filepath.Join(".", name)
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "trySteerEnqueue" || len(call.Args) != 5 {
				return true
			}
			source, kind := call.Args[3], call.Args[4]
			if isEmptyStringLiteral(source) && isEmptyStringLiteral(kind) {
				t.Errorf("%s: trySteerEnqueue call passes literal \"\" for both source and kind; this steer renders unlabelled with no way to tell live or on reload", fset.Position(call.Pos()))
			}
			return true
		})
	}
}

// isEmptyStringLiteral reports whether e is the literal "" -- a static check,
// not a runtime one: a variable that happens to hold "" at runtime does not
// match, matching this test's target (a call site that never wired a kind
// through) rather than a value that could be non-empty depending on the
// caller.
func isEmptyStringLiteral(e ast.Expr) bool {
	lit, ok := e.(*ast.BasicLit)
	return ok && lit.Kind == token.STRING && lit.Value == `""`
}
