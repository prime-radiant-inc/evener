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
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/internal/turn"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/internal/testwait"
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
	// session_stop_and_queued_work_test.go already fail if restore stops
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

// The daemon wakes a session with notification frames — <delegate-notification>
// for a subagent's report or quiet watchdog, <job-notification> for a
// background job or watch — appended as steering turns. Both clients parse
// those frames out of the steering item's text, and a parser tested against
// hand-built frames pins a shape the daemon may never send: the web's
// delegate parser read status/description/excerpt markup that
// delegateNotificationContent never writes, so every real subagent report
// rendered as an empty card, with a green suite the whole time.
//
// This test is the corpus that closes that gap. Every case builds its frame
// with the real producer (delegateNotificationContent over the packet
// delegateFinishFromRun settles, delegateQuietAttentionContent,
// delivery.FormatJobNotificationBlock), wraps it in a steering turn the way the
// producers append it, and projects that turn through apptranscript the way
// history reaches the wire. The AppWire package's steeringNotifications tests
// and the phone's transcript row tests read the file this test pins.
//
// Regenerate after an intentional frame change with `make fuzz-goldens`
// (wire_fixture_test.go).

// notificationWireFixturePath is the committed corpus both clients read.
const notificationWireFixturePath = "testdata/notificationwire/steering.json"

type notificationWireFixture struct {
	Case string             `json:"case"`
	Note string             `json:"note"`
	Item appwire.ThreadItem `json:"item"`
}

func notificationWireDelegateFrame(t *testing.T, delegateID, name string, inputs delegateTerminalRunInputs) string {
	t.Helper()
	return notificationWireBarePacketFrame(t, delegateID, name, *delegateFinishFromRun(inputs).packet)
}

func notificationWireBarePacketFrame(t *testing.T, delegateID, name string, packet delegatestore.TerminalPacket) string {
	t.Helper()
	content, err := delegateNotificationContent(delegateDeliveryPlan{delegateID: delegateID, name: name, packet: packet})
	if err != nil {
		t.Fatalf("delegate frame %s: %v", delegateID, err)
	}
	return content
}

// notificationWireStopFrame is the frame an owner receives when a parent's
// stop ends the generation: the packet stoppedGenerationFinishEvent puts on
// the RunFinished event, from the run loop's own packet when it left one.
func notificationWireStopFrame(t *testing.T, delegateID, name string, runPacket *delegatestore.TerminalPacket) string {
	t.Helper()
	event, _ := stoppedGenerationFinishEvent(delegateLease{delegateID: delegateID, generation: 1}, runPacket, wireFixtureStart)
	return notificationWireBarePacketFrame(t, delegateID, name, *event.RunFinished.Packet)
}

func notificationWireDescriptor(name string) delegatestore.Descriptor {
	return delegatestore.Descriptor{
		Name:        name,
		Task:        "Find and fix the race between tree settle and the drain.",
		Description: name,
		AgentType:   "general-purpose",
	}
}

// notificationWireAttention is the steering turn an attention message
// appends as (delivery.AttentionTurn), with its random stable turn id pinned
// so the corpus stays byte-stable.
func notificationWireAttention(attentionID, text string) schema.Turn {
	turn := delivery.AttentionTurn(attentionID, llm.User(text), wireFixtureStart)
	turn.StableTurnID = "q_fixture_" + attentionID
	return turn
}

// notificationWireReminder is the job notification reminder turn a session
// appends when a background job or watch wakes it (kindedSteeringTurn).
func notificationWireReminder(blocks ...string) schema.Turn {
	turn := kindedSteeringTurn(strings.Join(blocks, "\n"), events.SteeringKindNotification, "turn_1")
	turn.Timestamp = wireFixtureStart
	return turn
}

func notificationWireReport(delegateID string) string {
	return delegateAttentionID(delegatetree.DeliveryID(delegateID, 1))
}

func TestSteeringNotificationWireFixtures(t *testing.T) {
	t.Parallel()
	ranFor := func(minutes int) (time.Time, time.Time) {
		return wireFixtureStart, wireFixtureStart.Add(time.Duration(minutes) * time.Minute)
	}
	reportedStart, reportedEnd := ranFor(2)
	failedStart, failedEnd := ranFor(6)
	stoppedStart, stoppedEnd := ranFor(1)
	exhaustedStart, exhaustedEnd := ranFor(14)

	shell := func(jobID, intent string, status jobstore.Status, reason string, exitCode *int) delivery.JobNotification {
		return delivery.JobNotification{
			JobID:         jobID,
			JobType:       string(jobstore.JobShell),
			Intent:        intent,
			Status:        string(status),
			Reason:        reason,
			ExitCode:      exitCode,
			TranscriptRef: jobstore.ShellTranscriptRef(jobID),
		}
	}
	// Statuses, reasons and exit codes as job_shell.go's terminal status
	// assigns them: exit_zero, exit_nonzero, and -1 with killed_by_signal.
	shellCompleted := shell("job_7", "Run the agent tests", jobstore.StatusCompleted, "exit_zero", new(0))
	shellCompleted.OutputBytes = 41
	shellFailed := shell("job_8", "Run the tree tests under -race", jobstore.StatusCommandExitedNonzero, "exit_nonzero", new(1))
	shellFailed.Description = "Race detector pass"
	shellFailed.OutputBytes = 96
	shellStopped := shell("job_9", "Tail the hub log", jobstore.StatusStopped, "stopped_by_parent", nil)
	shellKilled := shell("job_11", "Serve the docs preview", jobstore.StatusCommandKilled, "killed_by_signal: SIGKILL", new(-1))
	shellCancelled := shell("job_12", "Rebuild the fuzz corpus", jobstore.StatusCancelled, "cancelled", nil)
	shellUnderDelegate := shell("job_10", "Run the settle tests", jobstore.StatusCompleted, "exit_zero", new(0))
	timerFired := delivery.JobNotification{
		JobType:         delivery.JobNotificationEventWatch,
		Status:          delivery.JobNotificationEventWatch,
		WatchID:         "watch_3",
		IntervalSeconds: 300,
		Terminal:        true,
		Note:            "Check whether CI finished.",
	}
	watchSend := delivery.WatchSendTokenNotification("", jobstore.WatchSendState{
		Key:           jobstore.WatchSendKey{ResolvedWatchedIdentity: "job_7"},
		TriggerReason: "output_match: PASS",
		DeliveryID:    "wsd_1",
	})
	watchSend.WatchSendFrame = "CI finished: 3 checks passed."
	// A job-targeted watch delivers the finished job's own identity: the
	// notification starts as the thin generic watch shape and the watch-fire
	// path stamps the completed job onto it. The watched job here exited 1.
	watchOnFailedJob := newTestJM(t).watchNotificationFromWatch(&watchConfig{watchID: "watch_1"}, shellFailed.JobID, "output_match: FAIL", nil)
	watchOnFailedJob = delivery.WithJobFinishedIdentity(watchOnFailedJob, events.JobFinishedData{
		JobID:         shellFailed.JobID,
		JobType:       shellFailed.JobType,
		Status:        shellFailed.Status,
		Reason:        shellFailed.Reason,
		ExitCode:      shellFailed.ExitCode,
		OutputBytes:   shellFailed.OutputBytes,
		TranscriptRef: shellFailed.TranscriptRef,
		Description:   shellFailed.Description,
		Intent:        shellFailed.Intent,
	})
	// The send-rail diagnostic wordings: a failed send, a dropped feed, a
	// skipped attach scan, and the runtime fallback drop. Each names a failed
	// delivery, never a trigger.
	watchSendFailed := watchSendDiagnosticNotification("watch_2", "job_7", "watch send failed: delivery_id=wd_2: child unreachable: output_match: PASS")
	watchOutputDropped := delivery.WatchNotification("job_7", "output dropped: feed offset regressed from 10 to 5")
	watchAttachScanSkipped := newTestJM(t).watchNotificationFromWatch(&watchConfig{watchID: "watch_5"}, "job_7", "output_match attach scan skipped: offset outside the readable window", nil)
	watchChildUnreachable := watchSendDiagnosticNotification("watch_6", "job_7", "child unreachable: output_match: PASS")
	// The runaway guard's diagnostic drops a condition fire's notification, and
	// the restart drain's failure fallback renders a pending failed job record
	// itself, prefixed "child unreachable:"; that one is a job frame, not a
	// watch.
	watchRunawayDropped := watchSendDiagnosticNotification("watch_7", "job_7", "watch notification dropped: runaway")
	unreachableFailedChild := delivery.FromRecord(&jobstore.JobRecord{
		JobID:    "job_12",
		Type:     jobstore.JobShell,
		Status:   jobstore.StatusCommandExitedNonzero,
		Reason:   "exit_nonzero",
		Intent:   "Run the settle tests",
		ExitCode: new(1),
	})
	unreachableFailedChild.Reason = "child unreachable: " + unreachableFailedChild.Reason
	completedExcerpt := delivery.NotificationExcerpt{Text: "ok  \tprimeradiant.com/evener/agent\t12.3s", Complete: true}
	failedExcerpt := delivery.NotificationExcerpt{
		Text:     "--- FAIL: TestTreeSettle (0.02s)\n    tree_test.go:88: drain ran before settle\nFAIL",
		Complete: true,
	}
	frame := func(n delivery.JobNotification, excerpt delivery.NotificationExcerpt) string {
		return delivery.FormatJobNotificationBlock(n, excerpt, delivery.TranscriptReaderDirect)
	}
	const entityText = `& < &lt; &amp; &amp;lt; " > ' &quot; &gt; &#39;`
	entityMessage, err := json.Marshal(entityText)
	if err != nil {
		t.Fatal(err)
	}
	entityWatch := newTestJM(t).watchNotificationFromWatch(&watchConfig{note: entityText}, "", "entity note", nil)

	cases := []struct {
		name string
		note string
		turn schema.Turn
	}{
		{
			name: "job-literal-entities",
			note: "Literal sender entities survive a real job excerpt body round trip.",
			turn: notificationWireReminder(frame(shellCompleted, delivery.NotificationExcerpt{Text: entityText, Complete: true})),
		},
		{
			name: "delegate-update-literal-entities",
			note: "Literal sender entities survive a real delegate update body round trip, while attributes retain their full codec.",
			turn: notificationWireAttention("entity_update", notificationWireBarePacketFrame(t, "dlg_entities", entityText, delegatestore.TerminalPacket{Kind: delegatestore.PacketUpdate, Message: entityMessage})),
		},
		{
			name: "watch-note-literal-entities",
			note: "Condition watch notes pass through the central body encoder exactly once.",
			turn: notificationWireReminder(frame(entityWatch, delivery.NotificationExcerpt{})),
		},
		{
			name: "delegate-reported",
			note: "A named subagent communicated its report and finished. The body is the TerminalPacket JSON; message is a JSON string.",
			turn: notificationWireAttention(notificationWireReport("dlg_1"), notificationWireDelegateFrame(t, "dlg_1", "Fix race in tree settle", delegateTerminalRunInputs{
				result:       "Done: the settle pass now waits for the drain.\n\nTests: go test ./agent/... passes.",
				communicated: true,
				descriptor:   notificationWireDescriptor("Fix race in tree settle"),
				startedAt:    reportedStart,
				endedAt:      reportedEnd,
			})),
		},
		{
			name: "delegate-failed-unnamed",
			note: "A subagent with no name failed without reporting: kind terminal_error, metadata outcome failed, and no name attribute.",
			turn: notificationWireAttention(notificationWireReport("dlg_2"), notificationWireDelegateFrame(t, "dlg_2", "", delegateTerminalRunInputs{
				runErr:     errors.New("go test exited 1 three times"),
				descriptor: notificationWireDescriptor(""),
				startedAt:  failedStart,
				endedAt:    failedEnd,
			})),
		},
		{
			name: "delegate-stopped",
			note: "A subagent the user stopped: kind terminal_error, metadata outcome cancelled.",
			turn: notificationWireAttention(notificationWireReport("dlg_3"), notificationWireDelegateFrame(t, "dlg_3", "Check drain ordering", delegateTerminalRunInputs{
				runErr:        context.Canceled,
				stoppedByUser: true,
				descriptor:    notificationWireDescriptor("Check drain ordering"),
				startedAt:     stoppedStart,
				endedAt:       stoppedEnd,
			})),
		},
		{
			name: "delegate-stopped-by-parent",
			note: "The packet a parent's stop settles when the run left none: kind terminal_error, metadata outcome stopped, reason stopped_by_parent.",
			turn: notificationWireAttention(notificationWireReport("dlg_4"), notificationWireStopFrame(t, "dlg_4", "Tail the hub log", nil)),
		},
		{
			name: "delegate-stopped-by-parent-mid-run",
			note: "A parent's stop that cancelled a run which left its own packet: the run loop's packet is carried, metadata outcome cancelled.",
			turn: notificationWireAttention(notificationWireReport("dlg_6"), notificationWireStopFrame(t, "dlg_6", "Index the docs", delegateFinishFromRun(delegateTerminalRunInputs{
				runErr:     context.Canceled,
				descriptor: notificationWireDescriptor("Index the docs"),
				startedAt:  stoppedStart,
				endedAt:    stoppedEnd,
			}).packet)),
		},
		{
			name: "delegate-exhausted",
			note: "A subagent that ran out of its turn budget: kind terminal_error, metadata outcome exhausted.",
			turn: notificationWireAttention(notificationWireReport("dlg_5"), notificationWireDelegateFrame(t, "dlg_5", "Sweep the flaky tests", delegateTerminalRunInputs{
				runErr:     &budgetExhaustionError{Budget: exhaustedBudgetTurns, Limit: 40},
				descriptor: notificationWireDescriptor("Sweep the flaky tests"),
				startedAt:  exhaustedStart,
				endedAt:    exhaustedEnd,
			})),
		},
		{
			name: "delegate-quiet",
			note: "The quiet watchdog: a plain-text body with no packet and no name attribute.",
			turn: notificationWireAttention(
				delegateQuietAttentionID(delegateLease{delegateID: "dlg_1", generation: 1}),
				delegateQuietAttentionContent(delegateLease{delegateID: "dlg_1", generation: 1}, delegateQuietWindow, wireFixtureStart.Add(time.Minute)),
			),
		},
		{
			name: "delegate-update",
			note: "A named subagent's mid-work update, communicate(end_turn=false): kind update, and the body is its message with \"<\" escaped.",
			turn: notificationWireAttention(
				delegateAttentionID(delegatestore.UpdateDeliveryID("dlg_1", 7)),
				notificationWireBarePacketFrame(t, "dlg_1", "Fix race in tree settle", delegatestore.TerminalPacket{
					Kind:    delegatestore.PacketUpdate,
					Message: json.RawMessage(`"Which table holds the drain cursor: tree_state or drain_log? I need it before I add the index for seq < head."`),
				}),
			),
		},
		{
			name: "job-shell-completed",
			note: "A background shell job that exited 0, with its complete output as the excerpt.",
			turn: notificationWireReminder(frame(shellCompleted, completedExcerpt)),
		},
		{
			name: "job-shell-failed",
			note: "A background shell job whose command exited 1.",
			turn: notificationWireReminder(frame(shellFailed, failedExcerpt)),
		},
		{
			name: "job-shell-killed",
			note: "A background shell job whose command a signal killed.",
			turn: notificationWireReminder(frame(shellKilled, delivery.NotificationExcerpt{})),
		},
		{
			name: "job-shell-cancelled",
			note: "A background shell job that was cancelled.",
			turn: notificationWireReminder(frame(shellCancelled, delivery.NotificationExcerpt{})),
		},
		{
			name: "job-shell-attention",
			note: "A stable shell job a subagent started, delivered to its owner through the attention path: no steering kind.",
			turn: notificationWireAttention(job.ShellAttentionID("job_10", "gen_1"), frame(shellUnderDelegate, delivery.NotificationExcerpt{})),
		},
		{
			name: "job-pair",
			note: "Two notifications delivered in one steering turn, joined the way formatJobNotificationReminder joins them.",
			turn: notificationWireReminder(frame(shellStopped, delivery.NotificationExcerpt{}), frame(timerFired, delivery.NotificationExcerpt{})),
		},
		{
			name: "job-watch-send",
			note: "A watch's send frame delivered on its trigger.",
			turn: notificationWireReminder(frame(watchSend, delivery.NotificationExcerpt{})),
		},
		{
			name: "job-watch-exit-nonzero",
			note: "A job-targeted watch delivers the finished job's own identity; the watched job exited 1, so the watch frame carries a nonzero exit.",
			turn: notificationWireReminder(frame(watchOnFailedJob, failedExcerpt)),
		},
		{
			name: "job-watch-send-failed",
			note: "A send-rail diagnostic: the watch's delivery failed, so the frame names a failure reason rather than a trigger.",
			turn: notificationWireReminder(frame(watchSendFailed, delivery.NotificationExcerpt{})),
		},
		{
			name: "job-watch-output-dropped",
			note: "The feed guard dropped a watch's output, so the frame names a failed delivery.",
			turn: notificationWireReminder(frame(watchOutputDropped, delivery.NotificationExcerpt{})),
		},
		{
			name: "job-watch-attach-scan-skipped",
			note: "The attach scan could not install the watch's level-trigger, so the frame names a failed delivery.",
			turn: notificationWireReminder(frame(watchAttachScanSkipped, delivery.NotificationExcerpt{})),
		},
		{
			name: "job-watch-child-unreachable",
			note: "The runtime fallback drop for an unreachable child, carried on a send-rail diagnostic frame.",
			turn: notificationWireReminder(frame(watchChildUnreachable, delivery.NotificationExcerpt{})),
		},
		{
			name: "job-watch-runaway-dropped",
			note: "The runaway guard dropped a condition fire's notification: a send-rail diagnostic, never a trigger.",
			turn: notificationWireReminder(frame(watchRunawayDropped, delivery.NotificationExcerpt{})),
		},
		{
			name: "job-record-child-unreachable-failed",
			note: "The restart drain renders a pending failed job record itself, prefixed child unreachable: a failed job frame, not a watch.",
			turn: notificationWireReminder(frame(unreachableFailedChild, delivery.NotificationExcerpt{})),
		},
	}

	got := make([]notificationWireFixture, 0, len(cases))
	for i, tc := range cases {
		items, _ := apptranscript.ProjectTurnParts("turn_1", i, tc.turn, nil, nil, nil)
		if len(items) != 1 {
			t.Fatalf("%s: projected %d items, want 1", tc.name, len(items))
		}
		got = append(got, notificationWireFixture{Case: tc.name, Note: tc.note, Item: items[0]})
	}
	checkWireFixture(t, notificationWireFixturePath, got, "the AppWire package, frontend and iPhone tests that read it")
}

// resumeStoppedSession is what `evener --resume` finds after a person steered a
// turn, stopped it and let the daemon exit: "steer-parked" and "queued-parked"
// are held.
func resumeStoppedSession(t *testing.T) (*Session, *fakeAdapter) {
	t.Helper()
	dir := t.TempDir()
	stopped := newQueuePersistTestSession(t, dir)
	serveSessionWithMutationStore(t, stopped)
	steerThenStop(t, stopped, "queued-parked")
	id := stopped.ID()
	stopped.Close()

	meta, err := schema.LoadSessionMeta(dir, id)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	adapter := newFakeAdapter("openai", repeatFinalResponse(6, "done")...)
	client := llm.NewClient()
	client.Register(adapter)
	cfg := RestoreSessionConfig{StateDir: dir, testOnly: sharingHostProbe(testConfig{})}
	s, err := RestoreSessionFromMetaWithConfig(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), meta, cfg)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	t.Cleanup(s.Close)
	drainSessionEvents(s)
	if err := s.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	requireBothHeld(t, s)
	return s, adapter
}

func requireBothHeld(t *testing.T, s *Session) {
	t.Helper()
	requireSteerParked(t, s)
	snapshot := s.clientMutations.Snapshot()
	if !snapshot.QueueHeld || len(snapshot.InputQueue) != 1 {
		t.Fatalf("queue held = %t with %d messages, want the one parked message held", snapshot.QueueHeld, len(snapshot.InputQueue))
	}
}

// The person writes again on the command line. Their turn takes the parked
// steer, and the parked message runs after it, as after a turn/start.
func TestDirectPromptTakesTheParkedSteer(t *testing.T) {
	t.Parallel()
	s, adapter := resumeStoppedSession(t)

	const prompt = "carry on from the command line"
	if _, err := s.ProcessInput(context.Background(), prompt, nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := deliveredSteers(s); !slices.Equal(got, []string{"steer-parked"}) {
		t.Fatalf("delivered steers = %v, want the parked one once", got)
	}
	var turns []llm.Request
	for _, req := range adapter.Requests() {
		if !isSessionNamerRequest(req) && requestContainsText(req, prompt) {
			turns = append(turns, req)
		}
	}
	if len(turns) != 2 {
		t.Fatalf("%d model requests carry the prompt, want its turn's and the parked message's", len(turns))
	}
	if !requestContainsText(turns[0], parkedSteerText) || requestContainsText(turns[0], "text of queued-parked") {
		t.Fatal("the prompt's turn must carry the parked steer and not the parked message")
	}
	if !requestContainsText(turns[1], "text of queued-parked") {
		t.Fatal("the parked message did not run after the prompt")
	}
	snapshot := s.clientMutations.Snapshot()
	if snapshot.SteeringHeld || snapshot.QueueHeld || len(snapshot.InputQueue) != 0 {
		t.Fatalf("held steer = %t, held queue = %t, %d queued; want all released", snapshot.SteeringHeld, snapshot.QueueHeld, len(snapshot.InputQueue))
	}
}

// Only the person ends the wait: the harness's own prompt and an owner's message
// to its delegate claim a turn the same way and leave what the Stop parked.
func TestAPromptNoPersonWroteLeavesTheHolds(t *testing.T) {
	t.Parallel()
	for name, run := range map[string]func(*Session) error{
		"harness prompt": func(s *Session) error {
			_, err := s.processInputWithProvenance(context.Background(), "address the hook feedback", nil, nil)
			return err
		},
		"message to a delegate": func(s *Session) error {
			ctx := context.WithValue(context.Background(), delegateRunLeaseContextKey{}, delegateLease{})
			return s.acceptUserInput(ctx, "do this part", nil, nil, true)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, _ := resumeStoppedSession(t)
			before := s.clientMutations.Snapshot().AcceptedTurns
			if err := run(s); err != nil {
				t.Fatalf("run: %v", err)
			}
			if got := s.clientMutations.Snapshot().AcceptedTurns; got != before+1 {
				t.Fatalf("accepted turns = %d, want %d: the input took no turn", got, before+1)
			}
			requireBothHeld(t, s)
		})
	}
}

// A prompt the turn limit refuses never runs, so nothing would carry the steer.
func TestARefusedDirectPromptLeavesTheHolds(t *testing.T) {
	t.Parallel()
	s, _ := resumeStoppedSession(t)
	s.cfg.MaxTurns = 1
	if _, err := s.ProcessInput(context.Background(), "carry on", nil); err == nil {
		t.Fatal("precondition: the turn limit did not refuse the prompt")
	}
	requireBothHeld(t, s)
}

// The Stop also parked a delegate's report. The prompt that ends the wait wakes
// the session for it, as every other way of writing again does.
func TestDirectPromptReleasesParkedDelegateReports(t *testing.T) {
	t.Parallel()
	s, _, notifies, _ := newAttentionLivelockSession(t, nil)
	drainSessionEvents(s)
	armOneRootAttention(t, s, "dlg_parked", "delegate:dlg_parked/delivery/1")
	if _, err := s.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "stop-over-attention",
	}, func() {}); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if wake, _, pending := attentionRailState(s); wake || pending != 1 {
		t.Fatalf("precondition: wake=%t pending=%d after the Stop", wake, pending)
	}
	before := notifies.Load()

	if err := s.acceptUserInput(context.Background(), "carry on", nil, nil, true); err != nil {
		t.Fatalf("accept the prompt: %v", err)
	}
	if wake, _, pending := attentionRailState(s); !wake || pending != 1 || notifies.Load() == before {
		t.Fatalf("wake=%t pending=%d notified=%t, want the report's wake", wake, pending, notifies.Load() != before)
	}
}
