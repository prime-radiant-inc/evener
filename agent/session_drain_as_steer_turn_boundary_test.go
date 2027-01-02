package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/filetool"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/readhistory"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// heldLegAdapter parks the FIRST model call until the test releases it and
// answers every call with a terminal response, recording each request. It is
// the skill guard's provider "hold" in miniature: a turn whose in-flight leg
// the test can drain a queue into before the leg returns. (stopHoldAdapter's
// first call returns only on cancellation and closeRaceAdapter holds every
// call, so neither can release the first leg and answer the second.)
type heldLegAdapter struct {
	entered chan struct{} // closed when the first call arrives
	release chan struct{} // closed by the test to let the first call return

	mu       sync.Mutex
	requests []llm.Request
	// later, when set, answers the calls after the first in order (the first
	// always answers with a terminal response once released); calls past its
	// end answer terminally too.
	later []func(llm.Request) llm.Response
	// holdCall is the call that parks until release: the first unless set.
	holdCall int
}

func newHeldLegAdapter() *heldLegAdapter {
	return &heldLegAdapter{entered: make(chan struct{}), release: make(chan struct{})}
}

func (a *heldLegAdapter) Name() string { return "openai" }

func (a *heldLegAdapter) Complete(_ context.Context, req llm.Request) (llm.Response, error) {
	a.mu.Lock()
	a.requests = append(a.requests, req)
	n := len(a.requests)
	a.mu.Unlock()
	if n == max(a.holdCall, 1) {
		close(a.entered)
		<-a.release
	}
	var resp llm.Response
	if n >= 2 && n-2 < len(a.later) {
		resp = a.later[n-2](req)
	} else {
		resp = agenttest.FinalResponse(fmt.Sprintf("leg %d done", n))
	}
	resp.Provider = a.Name()
	resp.Model = req.Model
	return resp, nil
}

func (a *heldLegAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func (a *heldLegAdapter) Requests() []llm.Request {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]llm.Request{}, a.requests...)
}

// boundaryTransitions renders the events that tell a client where the session
// stands -- turn openings and session ends with the state they carry -- in
// stream order, so a failure names what a client would have seen.
func boundaryTransitions(seen []events.SessionEvent) []string {
	var out []string
	for _, ev := range seen {
		switch ev.Kind {
		case events.EventTurnStarted:
			out = append(out, "turn_started:"+ev.Data.(events.TurnStartedData).TurnID)
		case events.EventUserInput:
			out = append(out, "user_input:"+ev.Data.(events.UserInputData).StableTurnID)
		case events.EventSessionEnd:
			data := ev.Data.(events.SessionEndData)
			out = append(out, "session_end:"+data.Reason+":"+data.State)
		}
	}
	return out
}

// recordEvents joins the session's lossless event stream; the returned func
// closes the session, waits for the stream to drain, and hands back everything
// it saw.
func recordEvents(s *Session) func() []events.SessionEvent {
	var mu sync.Mutex
	var seen []events.SessionEvent
	drained := make(chan struct{})
	s.ConsumeEventsLossless(func(ev events.SessionEvent) {
		mu.Lock()
		seen = append(seen, ev)
		mu.Unlock()
	}, func() { close(drained) })
	return func() []events.SessionEvent {
		s.Close()
		<-drained
		mu.Lock()
		defer mu.Unlock()
		return seen
	}
}

// drainMidHeldLeg runs one input whose first model call is held, drains a
// queued entry as steering while that call is in flight, and returns the
// drain's reserved turn id (the carrier's) plus the channel ProcessInput's
// result lands on. release is left to the caller.
func drainMidHeldLeg(ctx context.Context, t *testing.T, s *Session, adapter *heldLegAdapter) (carrierTurnID string, done <-chan error) {
	t.Helper()
	result := make(chan error, 1)
	go func() {
		_, err := s.ProcessInput(ctx, "open a long turn for the queue", nil)
		result <- err
	}()
	testwait.Receive(t, "the first model call to arrive", adapter.entered)
	queueOneMutation(t, s, "cm-queued-second-pass", "second pass")
	revision := s.clientMutations.Snapshot().QueueRevision
	drain, err := s.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{
		ClientMutationID:      "cm-drain-mid-leg",
		ExpectedQueueRevision: revision,
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationDrainAsSteer: %v", err)
	}
	if drain.Receipt.TurnID == "" {
		t.Fatalf("drain receipt carries no turn id: %+v", drain.Receipt)
	}
	return drain.Receipt.TurnID, result
}

func awaitInput(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("ProcessInput never returned")
		return nil
	}
}

// steerAppendRefusal drives the client-mutation transcript seam: while refuse
// is set, the transcript refuses the steering turn of one client mutation --
// a disk with room for everything but the steer -- and every other write
// lands for real. The writer is untouched, so nothing is poisoned.
type steerAppendRefusal struct {
	refuse   atomic.Bool
	refusals atomic.Int32
	// onRefuse, when set, runs on the refusing write before it fails -- the
	// moment the steer is popped and its append is about to fail.
	onRefuse func()
}

func refuseSteerAppends(s *Session, clientMutationID string) *steerAppendRefusal {
	r := &steerAppendRefusal{}
	s.clientMutationTranscriptAppend = func(turn schema.Turn) error {
		if r.refuse.Load() && turn.Kind == schema.TurnSteering && turn.ClientMutationID == clientMutationID {
			r.refusals.Add(1)
			if r.onRefuse != nil {
				r.onRefuse()
			}
			return errors.New("injected: no space left on device")
		}
		return s.writeTranscriptDurableLocked(turn)
	}
	return r
}

// countingUserInputWake installs the daemon's pending-input wake seam and
// returns a channel that receives one value per wake.
func countingUserInputWake(s *Session) chan struct{} {
	wakes := make(chan struct{}, 64)
	s.SetPendingUserInputWakeFunc(func() {
		select {
		case wakes <- struct{}{}:
		default:
		}
	})
	return wakes
}

func drainWakes(wakes <-chan struct{}) {
	for {
		select {
		case <-wakes:
		default:
			return
		}
	}
}

// stopFromTheClaimWindow is the daemon's Stop (cmd/evener/serve.go's
// cancelAndWait) armed to land in a window a test opens: cancel the running
// input, wait for the runner to unwind, then finalize. The returned func runs
// it and waits only until the cancel landed, so the code under test resumes
// with the Stop in flight; processDone is what the Stop then waits on.
func stopFromTheClaimWindow(s *Session, cancel context.CancelFunc, processDone <-chan struct{}) (stop func(), result <-chan error) {
	interruptDone := make(chan error, 1)
	var once sync.Once
	return func() {
		once.Do(func() {
			cancelled := make(chan struct{})
			go func() {
				_, err := s.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
					ClientMutationID: "stop-in-the-window",
				}, func() {
					cancel()
					close(cancelled)
					<-processDone
				})
				interruptDone <- err
			}()
			<-cancelled
		})
	}, interruptDone
}

// TestDrainAsSteerKeepsTheTurnOpenUntilItsSteeringLegRuns is the measured
// failure from issue #1308 (CI run 34900212155): the queue was drained as
// steering while the turn's model call was in flight, that call came back a
// terminal communicate, and the turn settled idle -- EventSessionEnd with
// state idle, the wire's "offer a fresh turn" -- while the drained text was
// still undispatched. A wake opened the carrier turn ~0.9s later. Any client
// reading the status offered a fresh turn on a session that still owed the
// user a leg.
//
// The contract this pins: the input that drained the queue is not over until
// the steering it produced has run. The steering leg runs inside the same
// ProcessInput call, and the only EventSessionEnd of that call comes after the
// carrier turn opened.
func TestDrainAsSteerKeepsTheTurnOpenUntilItsSteeringLegRuns(t *testing.T) {
	t.Parallel()
	adapter := newHeldLegAdapter()
	s := newTestSessionForEnvctx(t, withAdapter(adapter))
	seen := recordEvents(s)
	if err := s.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}

	carrier, done := drainMidHeldLeg(context.Background(), t, s, adapter)
	close(adapter.release)
	if err := awaitInput(t, done); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	transitions := boundaryTransitions(seen())

	requests := adapter.Requests()
	if len(requests) != 2 || !requestContainsText(requests[1], "second pass") {
		t.Fatalf("ProcessInput returned after %d model call(s) with the drained steering leg undispatched; the session settled idle mid-turn (transitions: %s)",
			len(requests), strings.Join(transitions, " "))
	}
	carrierOpened := -1
	var sessionEnds []int
	for i, tr := range transitions {
		switch {
		case tr == "turn_started:"+carrier:
			carrierOpened = i
		case strings.HasPrefix(tr, "session_end:"):
			sessionEnds = append(sessionEnds, i)
		}
	}
	if carrierOpened < 0 {
		t.Fatalf("the drain's turn %s never opened (transitions: %s)", carrier, strings.Join(transitions, " "))
	}
	if len(sessionEnds) != 1 || sessionEnds[0] < carrierOpened {
		t.Fatalf("the input ended before its drained steering leg ran; want exactly one session end after %s opened (transitions: %s)",
			carrier, strings.Join(transitions, " "))
	}
	// idle or awaiting is settleTerminalState's call; what matters here is that
	// the one session end is the clean completion of BOTH legs.
	if got := transitions[sessionEnds[0]]; !strings.HasPrefix(got, "session_end:input_complete:") {
		t.Fatalf("session end = %s, want input_complete once both legs ran", got)
	}
}

// TestSteeringCarrierAppendFailureFailsTheTurnAndTheNextRunCarriesTheSteer
// is the failure policy, the same as a queued message whose append fails:
// the carrier's announced turn fails without a model request, the input ends
// with that error and the session idle, the steer stays accepted in the
// queue, parked runnable, and the next external wake -- not this input, and
// not a wake of the failure's own -- carries it. Nothing is lost and nothing
// is retried in a loop.
func TestSteeringCarrierAppendFailureFailsTheTurnAndTheNextRunCarriesTheSteer(t *testing.T) {
	t.Parallel()
	adapter := newHeldLegAdapter()
	s := newTestSessionForEnvctx(t, withAdapter(adapter))
	refusal := refuseSteerAppends(s, "cm-drain-mid-leg")
	wakes := countingUserInputWake(s)
	// The disk fills the moment the carrier is claimed. The wakes before this
	// point are the drain's own acceptance-time wake.
	s.cfg.testOnly.steeringCarrierClaimed = func(string) {
		drainWakes(wakes)
		refusal.refuse.Store(true)
	}
	seen := recordEvents(s)
	if err := s.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}

	carrier, done := drainMidHeldLeg(context.Background(), t, s, adapter)
	close(adapter.release)
	if err := awaitInput(t, done); err == nil || !strings.Contains(err.Error(), "stays queued") {
		t.Fatalf("ProcessInput returned %v, want the carrier's failure: its steering was not recorded", err)
	}
	if got := len(adapter.Requests()); got != 1 {
		t.Fatalf("provider requests = %d, want 1: a carrier whose steer was not recorded must not make a model request", got)
	}
	if got := refusal.refusals.Load(); got != 1 {
		t.Fatalf("steer appends attempted = %d within the input, want 1: the failed steer was tried again before the next run", got)
	}
	snapshot := s.clientMutations.Snapshot()
	if pending, ok := snapshot.PendingExecutions["cm-drain-mid-leg"]; !ok || pending.ExecutionState != "accepted" {
		t.Fatalf("the undelivered steer is pending=%v state=%q, want accepted", ok, pending.ExecutionState)
	}
	if snapshot.ActiveTurnID != "" {
		t.Fatalf("ActiveTurnID = %q after the input, want the carrier's claim released", snapshot.ActiveTurnID)
	}
	if !s.hasPendingUserSteering() {
		t.Fatal("the steer is not back in the queue: nothing will carry it")
	}
	if got := s.State(); got != SessionIdle {
		t.Fatalf("session state = %q after the input, want idle", got)
	}
	select {
	case <-wakes:
		t.Fatal("the failed append armed a wake of its own: with a disk that stays full that is a loop of failed carrier turns")
	default:
	}

	// The disk has room again, and the next external wake -- the attach-time
	// wake here -- carries the steer.
	refusal.refuse.Store(false)
	externalWake(s, wakes)
	if runs := runPendingInputOnEachWake(t, s, wakes, 5); runs != 1 {
		t.Fatalf("external wake runs = %d, want 1", runs)
	}
	if requests := adapter.Requests(); len(requests) != 2 || !requestContainsText(requests[1], "second pass") {
		t.Fatalf("the wake made %d request(s) in total and did not carry %q", len(requests), "second pass")
	}
	if _, still := s.clientMutations.Snapshot().PendingExecutions["cm-drain-mid-leg"]; still {
		t.Fatal("the steer is still pending after the wake delivered it")
	}

	// Within the input: one carrier turn, failed once, and the input ended as
	// a failed turn. What follows the first session end is the wake's run.
	carrierOpenings, turnFailures := 0, 0
	inputEnd := ""
	for _, ev := range seen() {
		if ev.Kind == events.EventSessionEnd {
			data := ev.Data.(events.SessionEndData)
			inputEnd = data.Reason + ":" + data.State
			break
		}
		switch ev.Kind {
		case events.EventTurnStarted:
			if ev.Data.(events.TurnStartedData).TurnID == carrier {
				carrierOpenings++
			}
		case events.EventError:
			turnFailures++
		}
	}
	if carrierOpenings != 1 || turnFailures != 1 || !strings.HasPrefix(inputEnd, "turn_failed:") {
		t.Fatalf("within the input: carrier openings=%d turn failures=%d session end=%q, want one carrier turn, failed once, ending the input as a failed turn",
			carrierOpenings, turnFailures, inputEnd)
	}
}

// TestStopInTheCarrierClaimWindowParksTheSteerForTheNextUserRun: the drain
// ladder claims the carrier (ActiveTurnID = the steer's reserved id) and only
// then opens the turn that takes the steer. A Stop landing between the two
// names the carrier. The steer it never took is a message the user still owes
// a run, exactly like a queued message a Stop returns to the queue (wms7): it
// stays accepted, parked behind the steering hold, and the user's next run
// carries it.
func TestStopInTheCarrierClaimWindowParksTheSteerForTheNextUserRun(t *testing.T) {
	t.Parallel()
	adapter := newHeldLegAdapter()
	s := newTestSessionForEnvctx(t, withAdapter(adapter))
	serveSession(t, s)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	processDone := make(chan struct{})
	stop, stopped := stopFromTheClaimWindow(s, cancel, processDone)
	s.cfg.testOnly.steeringCarrierClaimed = func(string) { stop() }
	if err := s.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}

	_, done := drainMidHeldLeg(ctx, t, s, adapter)
	close(adapter.release)
	err := awaitInput(t, done)
	close(processDone)
	if err == nil {
		t.Fatal("ProcessInput returned nil after the Stop; this test is not in the window it means to be")
	}
	if err := <-stopped; err != nil {
		t.Fatalf("InterruptClientMutation: %v", err)
	}

	snapshot := s.clientMutations.Snapshot()
	if pending, ok := snapshot.PendingExecutions["cm-drain-mid-leg"]; !ok || pending.ExecutionState != "accepted" {
		t.Fatalf("the steer the cancelled carrier never took is pending=%v state=%q, want accepted", ok, pending.ExecutionState)
	}
	if !snapshot.SteeringHeld {
		t.Fatal("the Stop parked nothing: the steer would be delivered by the next wake, the very run the user just stopped")
	}
	if snapshot.ActiveTurnID != "" || snapshot.InterruptFence != nil {
		t.Fatalf("ActiveTurnID=%q fence=%v after the Stop settled, want both clear", snapshot.ActiveTurnID, snapshot.InterruptFence)
	}
	if !s.hasPendingUserSteering() {
		t.Fatal("the durable steer has no in-memory copy: nothing will ever pop it")
	}
	if id, ok := s.claimSteeringCarrierTurn(); ok {
		t.Fatalf("claimSteeringCarrierTurn claimed %q while the steer is parked", id)
	}
	runUserTurnAndExpectTheSteerCarried(t, s, adapter)
}

// TestStopWhileTheCarrierIsAppendingParksTheSteer: a Stop lands after the
// carrier popped its steer and while the append is in flight; the append then
// fails. The steer never left accepted, the Stop's finalization parks it, no
// wake fires for it, and the user's next run carries it.
func TestStopWhileTheCarrierIsAppendingParksTheSteer(t *testing.T) {
	t.Parallel()
	adapter := newHeldLegAdapter()
	s := newTestSessionForEnvctx(t, withAdapter(adapter))
	serveSession(t, s)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	processDone := make(chan struct{})
	stop, stopped := stopFromTheClaimWindow(s, cancel, processDone)
	refusal := refuseSteerAppends(s, "cm-drain-mid-leg")
	refusal.refuse.Store(true)
	wakes := countingUserInputWake(s)
	refusal.onRefuse = func() {
		// The wakes before this point are the drain's own acceptance-time
		// wake; only what the Stop arms from here on is under test.
		drainWakes(wakes)
		stop()
	}
	if err := s.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}

	_, done := drainMidHeldLeg(ctx, t, s, adapter)
	close(adapter.release)
	awaitInput(t, done)
	close(processDone)
	if err := <-stopped; err != nil {
		t.Fatalf("InterruptClientMutation: %v", err)
	}
	if got := refusal.refusals.Load(); got != 1 {
		t.Fatalf("steer appends refused = %d, want 1; this test is not in the window it means to be", got)
	}

	snapshot := s.clientMutations.Snapshot()
	if pending, ok := snapshot.PendingExecutions["cm-drain-mid-leg"]; !ok || pending.ExecutionState != "accepted" {
		t.Fatalf("the steer is pending=%v state=%q, want accepted", ok, pending.ExecutionState)
	}
	if !snapshot.SteeringHeld {
		t.Fatal("the Stop's finalization left the steer unparked: the wake will deliver what the user just stopped")
	}
	// The Stop's own closing wake runs inside InterruptClientMutation and
	// stands down for a parked steer; nothing else arms one, and the retry
	// that used to is gone.
	select {
	case <-wakes:
		t.Fatal("a wake fired for the steer the Stop parked")
	default:
	}
	if id, ok := s.claimSteeringCarrierTurn(); ok {
		t.Fatalf("claimSteeringCarrierTurn claimed %q while the steer is parked", id)
	}
	refusal.refuse.Store(false)
	runUserTurnAndExpectTheSteerCarried(t, s, adapter)
}

// runUserTurnAndExpectTheSteerCarried is the user's next run after a Stop
// parked the drained steer: turn/start releases the hold, and the run's
// request carries the steer.
func runUserTurnAndExpectTheSteerCarried(t *testing.T, s *Session, adapter *heldLegAdapter) {
	t.Helper()
	if _, err := s.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "cm-start-after-stop",
		Input:            []appwire.InputItem{{Type: "text", Text: "carry on"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	if _, _, err := s.ProcessClientMutationStart(context.Background(), nil); err != nil {
		t.Fatalf("ProcessClientMutationStart: %v", err)
	}
	if requests := adapter.Requests(); len(requests) != 2 || !requestContainsText(requests[1], "second pass") {
		t.Fatalf("the user's next run made %d request(s) and did not carry the parked steer (want the second request to carry %q)", len(requests), "second pass")
	}
	if _, still := s.clientMutations.Snapshot().PendingExecutions["cm-drain-mid-leg"]; still || s.clientMutations.Committed().SteeringHeld {
		t.Fatalf("after the run: steer still pending=%v held=%v, want delivered and released", still, s.clientMutations.Committed().SteeringHeld)
	}
}

// restoreWithScriptedModel is the resume path `evener serve --resume` takes,
// with a scripted model so a run after the restore can complete.
func restoreWithScriptedModel(t *testing.T, dir, id string) *Session {
	t.Helper()
	meta, err := schema.LoadSessionMeta(dir, id)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	client := llm.NewClient()
	// Enough scripted rounds for the session namer and the turn: this restore
	// has no dedicated namer adapter.
	client.Register(newFakeAdapter("openai", repeatFinalResponse(4, "carried")...))
	restored, err := RestoreSessionFromMetaWithConfig(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), meta, RestoreSessionConfig{StateDir: dir})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	t.Cleanup(restored.Close)
	serveSession(t, restored)
	return restored
}

// TestRestoreReleasesACarrierClaimThatNeverRan is #1342. The carrier's claim
// publishes ActiveTurnID = the steer's reserved id durably, before the turn
// opens and takes the steer. A process death in that window leaves the slot
// named by a steer that is still accepted; the load-time sweep releases it
// (nothing re-runs a carrier by its id) and the steer, still pending, is
// carried by the next run.
func TestRestoreReleasesACarrierClaimThatNeverRan(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	crashed := newQueuePersistTestSession(t, dir)
	id := crashed.ID()
	serveSession(t, crashed)
	if err := crashed.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	if _, err := crashed.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "cm-carrier-crash",
		Input:            []appwire.InputItem{{Type: "text", Text: "carried after the restart"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	if _, ok := crashed.claimSteeringCarrierTurn(); !ok {
		t.Fatal("the steer could not claim a carrier turn; this test is not in the state it means to be")
	}
	// The process dies here: the claim is durable, the carrier never opened.
	crashed.Close()

	restored := restoreWithScriptedModel(t, dir, id)
	if got := restored.clientMutations.Snapshot().ActiveTurnID; got != "" {
		t.Fatalf("ActiveTurnID = %q after restore, want released: a carrier claim that never ran holds the slot against every later turn/start (#1342)", got)
	}
	if !restored.hasPendingUserSteering() {
		t.Fatal("the steer is no longer pending after restore; the release must not lose it")
	}
	if _, err := restored.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "cm-start-after-restart",
		Input:            []appwire.InputItem{{Type: "text", Text: "hello again"}},
	}); err != nil {
		t.Fatalf("turn/start after the restart: %v", err)
	}
	runServeProbes(t, restored)
	if pending := restored.clientMutations.Snapshot().PendingExecutions; len(pending) != 0 {
		t.Fatalf("still pending after the session ran: %v; want the steer carried and the start run", pending)
	}
}

// recordSteerWithFailedIncorporation takes the steer at the head of the queue
// and consumes it with a store that refuses the incorporation write: the
// transcript append lands, the store keeps the steer accepted, and the steer
// stays in flight in memory, marked recorded. This is the state a process dies
// in between the append and the mark.
func recordSteerWithFailedIncorporation(t *testing.T, s *Session, clientMutationID string) {
	t.Helper()
	msg, ok := s.popSteeringHead()
	if !ok || msg.ClientMutationID != clientMutationID {
		t.Fatalf("popSteeringHead took %q (ok=%v), want %q", msg.ClientMutationID, ok, clientMutationID)
	}
	s.clientMutations.Faults.BeforeEffectSnapshotRename = func() error {
		return errors.New("injected: incorporation write refused")
	}
	recorded := s.consumeSteeringMessage(msg)
	s.clientMutations.Faults.BeforeEffectSnapshotRename = nil
	if recorded != steeringDelivered {
		t.Fatalf("consumeSteeringMessage = %v; this test wants the steer delivered", recorded)
	}
	if state := s.clientMutations.Snapshot().PendingExecutions[clientMutationID].ExecutionState; state != "accepted" {
		t.Fatalf("the steer reads %q, want accepted: the fault did not land on the incorporation write", state)
	}
	s.mu.Lock()
	inTranscript := slices.ContainsFunc(s.history, func(turn schema.Turn) bool {
		return turn.Kind == schema.TurnSteering && turn.ClientMutationID == clientMutationID
	})
	s.mu.Unlock()
	if !inTranscript {
		t.Fatal("the transcript does not hold the steer; this test wants it recorded")
	}
	if s.hasPendingUserSteering() {
		t.Fatal("a recorded steer was re-queued: the in-flight window did not cover the failed incorporation write")
	}
}

// TestRestoreFinalizesARecordedSteerAndReleasesItsCarrierSlot: the transcript
// decides. A steer the transcript holds -- the carrier recorded it and the
// process died before the store's incorporation write -- is finalized at
// restore rather than queued and delivered a second time, and the slot its
// carrier claimed is released so the next turn/start is accepted.
func TestRestoreFinalizesARecordedSteerAndReleasesItsCarrierSlot(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	crashed := newQueuePersistTestSession(t, dir)
	id := crashed.ID()
	serveSession(t, crashed)
	if err := crashed.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	if _, err := crashed.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "cm-recorded-carrier",
		Input:            []appwire.InputItem{{Type: "text", Text: "recorded before the crash"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	carrier, ok := crashed.claimSteeringCarrierTurn()
	if !ok {
		t.Fatal("the steer could not claim a carrier turn; this test is not in the state it means to be")
	}
	recordSteerWithFailedIncorporation(t, crashed, "cm-recorded-carrier")
	if got := crashed.clientMutations.Snapshot().ActiveTurnID; got != carrier {
		t.Fatalf("ActiveTurnID = %q before the crash, want the carrier %q", got, carrier)
	}
	crashed.Close()

	restored := restoreWithScriptedModel(t, dir, id)
	snapshot := restored.clientMutations.Snapshot()
	if _, still := snapshot.PendingExecutions["cm-recorded-carrier"]; still {
		t.Fatal("restore left a steer the transcript holds pending")
	}
	if record := snapshot.Journal["cm-recorded-carrier"]; record.ExecutionState != "incorporated" || record.OperationState != mutationstore.OperationTerminal {
		t.Fatalf("the recorded steer's journal = %q/%q after restore, want terminal/incorporated", record.OperationState, record.ExecutionState)
	}
	if restored.hasPendingUserSteering() {
		t.Fatal("restore queued a steer the transcript already holds: it would be delivered a second time")
	}
	if snapshot.ActiveTurnID != "" {
		t.Fatalf("ActiveTurnID = %q after restore finalized the carrier's steer, want released: every later turn/start is refused", snapshot.ActiveTurnID)
	}
	if _, err := restored.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "cm-start-after-restart",
		Input:            []appwire.InputItem{{Type: "text", Text: "hello again"}},
	}); err != nil {
		t.Fatalf("turn/start after the restart: %v", err)
	}
}

// TestStopFinalizationMarksARecordedSteerAndReleasesTheHold: a passenger
// steer whose append landed but whose incorporation write the store refused
// is delivered, and a Stop must not park it. The daemon's order: the Stop is
// accepted (the hold is armed for the accepted steer), cancelAndWait ends the
// running turn, and that turn's completion finalizes the fence -- from the
// in-flight set, never a history scan -- marking the steer incorporated and
// releasing a hold that would otherwise name nothing (rule H, #710).
func TestStopFinalizationMarksARecordedSteerAndReleasesTheHold(t *testing.T) {
	t.Parallel()
	s := newQueuePersistTestSession(t, t.TempDir())
	defer s.Close()
	serveSessionWithMutationStore(t, s)
	runningStartTurn(t, s, "running-turn", "do the thing")
	if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-recorded-inline",
		Input:            []appwire.InputItem{{Type: "text", Text: "recorded inline"}},
	}); err != nil {
		t.Fatalf("steer: %v", err)
	}
	recordSteerWithFailedIncorporation(t, s, "steer-recorded-inline")

	if _, err := s.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "stop-over-recorded-steer",
	}, func() {
		// The cancelled turn unwinds and completes; its completion finalizes
		// the fence the Stop left.
		if err := s.completeClientMutationInterruptedTurn("running-turn"); err != nil {
			t.Errorf("complete the interrupted turn: %v", err)
		}
	}); err != nil {
		t.Fatalf("stop: %v", err)
	}
	snapshot := s.clientMutations.Snapshot()
	if _, still := snapshot.PendingExecutions["steer-recorded-inline"]; still {
		t.Fatal("the completion's finalization did not mark the recorded steer incorporated")
	}
	if snapshot.SteeringHeld {
		t.Fatal("the hold outlived the last steer: the next steer is accepted and silently parked (#710)")
	}
	if s.hasPendingUserSteering() {
		t.Fatal("a recorded steer is back in the queue after the Stop: it would be delivered a second time")
	}
	if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-after-stop",
		Input:            []appwire.InputItem{{Type: "text", Text: "runs"}},
	}); err != nil {
		t.Fatalf("steer after the Stop: %v", err)
	}
	if _, ok := s.claimSteeringCarrierTurn(); !ok {
		t.Fatal("the next steer cannot claim a carrier: it is parked behind a hold that names nothing")
	}
}

// TestReleaseRetryWakesTheSteerBehindAStaleSlot: a slot left behind by a
// release write the store refused closes the steering rail (a claim refuses an
// occupied slot). When the release retry lands it wakes, so the steer behind
// the stale slot runs rather than waiting for an unrelated client action.
func TestReleaseRetryWakesTheSteerBehindAStaleSlot(t *testing.T) {
	t.Parallel()
	// A scripted model, so the carrier the wake runs can complete.
	dir := t.TempDir()
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", repeatFinalResponse(4, "carried")...))
	s, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer s.Close()
	serveSessionWithMutationStore(t, s)
	clk := agenttest.NewFakeClockAt(time.Date(2026, 9, 15, 9, 0, 0, 0, time.UTC))
	s.clock = clk
	if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-behind-stale-slot",
		Input:            []appwire.InputItem{{Type: "text", Text: "deliver me"}},
	}); err != nil {
		t.Fatalf("steer: %v", err)
	}
	carrier, ok := s.claimSteeringCarrierTurn()
	if !ok {
		t.Fatal("the steer could not claim a carrier turn; this test is not in the state it means to be")
	}
	// The carrier's release write is refused: the slot is stale, the release
	// retry is armed.
	s.clientMutations.Faults.BeforeEffectSnapshotRename = func() error {
		return errors.New("injected: release write refused")
	}
	if got := s.releaseRunningTurnID(carrier); got != turnNameReleaseStoreFailed {
		t.Fatalf("releaseRunningTurnID = %v, want the store failure that arms the release retry", got)
	}
	s.clientMutations.Faults.BeforeEffectSnapshotRename = nil
	wakes := countingUserInputWake(s)
	drainWakes(wakes)

	// The release retry lands on virtual time; Drain returns once its
	// callback has run.
	clk.Advance(backoff.InitialDelay)
	clk.Drain()
	if got := s.clientMutations.Snapshot().ActiveTurnID; got != "" {
		t.Fatalf("ActiveTurnID = %q after the release retry, want released; this test is not in the state it means to be", got)
	}
	select {
	case <-wakes:
	default:
		t.Fatal("the release retry landed and woke nobody: the steer behind the stale slot waits for an unrelated client action")
	}
	if _, ran, err := s.ProcessPendingUserInput(context.Background(), nil); err != nil || !ran {
		t.Fatalf("the wake's run: ran=%v err=%v, want the steer carried", ran, err)
	}
}

// TestInjectDrainedSteeringStopsAtTheFirstFailedAppend: the drain loop stops
// at a failed append. The failed steer goes back to the head of the queue, so
// a loop that carried on would pop the same steer again -- one attempt per
// peeked message, inside one turn -- and the steer behind it is left for the
// next drain.
func TestInjectDrainedSteeringStopsAtTheFirstFailedAppend(t *testing.T) {
	t.Parallel()
	s := newQueuePersistTestSession(t, t.TempDir())
	defer s.Close()
	serveSessionWithMutationStore(t, s)
	refusal := refuseSteerAppends(s, "steer-first")
	refusal.refuse.Store(true)
	if _, err := s.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "running-turn",
		Input:            []appwire.InputItem{{Type: "text", Text: "do the thing"}},
	}); err != nil {
		t.Fatalf("start: %v", err)
	}
	for _, steer := range []struct{ id, text string }{{"steer-first", "first steer"}, {"steer-second", "second steer"}} {
		if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
			ClientMutationID: steer.id,
			Input:            []appwire.InputItem{{Type: "text", Text: steer.text}},
		}); err != nil {
			t.Fatalf("steer %s: %v", steer.id, err)
		}
	}
	// Recording the turn's message drains the steering queue once:
	// injectDrainedSteering runs inside acceptUserInput.
	openAcceptedStart(t, s)

	if got := refusal.refusals.Load(); got != 1 {
		t.Fatalf("steer appends attempted = %d after one drain, want 1: the loop re-popped the failed steer", got)
	}
	snapshot := s.clientMutations.Snapshot()
	for _, id := range []string{"steer-first", "steer-second"} {
		if state := snapshot.PendingExecutions[id].ExecutionState; state != "accepted" {
			t.Fatalf("%s reads %q after the drain, want accepted (first returned, second untouched)", id, state)
		}
	}
	s.mu.Lock()
	queued := len(s.inbox.SteeringSnapshot())
	s.mu.Unlock()
	if queued != 2 {
		t.Fatalf("steering queue holds %d after the drain, want both steers still queued", queued)
	}
}

// TestCarrierClaimSkipsASteerInFlight: a steer whose append landed but whose
// incorporation write the store refused is accepted in the store and absent
// from the queue (in flight, recorded). A carrier claim that read the store
// alone took it as the head steer, drained a different steer under its id,
// and failed again on the next wake. Eligibility excludes in-flight steers.
func TestCarrierClaimSkipsASteerInFlight(t *testing.T) {
	t.Parallel()
	s := newQueuePersistTestSession(t, t.TempDir())
	defer s.Close()
	serveSessionWithMutationStore(t, s)
	if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-in-flight",
		Input:            []appwire.InputItem{{Type: "text", Text: "recorded, unmarked"}},
	}); err != nil {
		t.Fatalf("steer: %v", err)
	}
	recordSteerWithFailedIncorporation(t, s, "steer-in-flight")

	if carrier, _ := s.claimSteeringCarrierInput(); carrier.SteeringCarrier {
		t.Fatalf("claimSteeringCarrierInput claimed %q with only an in-flight steer in the store; the carrier would drain nothing and fail", carrier.ClientMutationID)
	}
	if got := s.clientMutations.Snapshot().ActiveTurnID; got != "" {
		t.Fatalf("ActiveTurnID = %q after a refused claim, want empty", got)
	}
	if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-queued",
		Input:            []appwire.InputItem{{Type: "text", Text: "queued behind it"}},
	}); err != nil {
		t.Fatalf("steer: %v", err)
	}
	carrier, _ := s.claimSteeringCarrierInput()
	if !carrier.SteeringCarrier || carrier.ClientMutationID != "steer-queued" {
		t.Fatalf("claimSteeringCarrierInput = %q ok=%v, want the queued steer behind the in-flight one", carrier.ClientMutationID, carrier.SteeringCarrier)
	}
}

// TestFailedSteeringSelectionLandsTheSteer: a steer whose skill selection
// cannot be prepared is recorded as a failure and retired from the store, and
// its in-flight window ends with it. Left in flight, every later carrier claim
// would skip a steer that no longer exists -- and skip whatever is queued
// behind it, since eligibility walks the order.
func TestFailedSteeringSelectionLandsTheSteer(t *testing.T) {
	t.Parallel()
	s := newQueuePersistTestSession(t, t.TempDir())
	defer s.Close()
	serveSessionWithMutationStore(t, s)
	if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-bad-skill",
		Input:            []appwire.InputItem{{Type: "skill", Name: "no-such-skill"}},
	}); err != nil {
		t.Fatalf("steer: %v", err)
	}
	msg, ok := s.popSteeringHead()
	if !ok || msg.ClientMutationID != "steer-bad-skill" {
		t.Fatalf("popSteeringHead took %q (ok=%v), want the steer", msg.ClientMutationID, ok)
	}
	if got := s.consumeSteeringMessage(msg); got != steeringRetired {
		t.Fatalf("consumeSteeringMessage = %v, want the steer retired: the failure record landed", got)
	}
	snapshot := s.clientMutations.Snapshot()
	if _, still := snapshot.PendingExecutions["steer-bad-skill"]; still || snapshot.Journal["steer-bad-skill"].ExecutionState != "failed" {
		t.Fatalf("the steer reads pending=%v journal=%q, want retired as failed", still, snapshot.Journal["steer-bad-skill"].ExecutionState)
	}
	if _, inFlight := s.steeringInFlightSample()["steer-bad-skill"]; inFlight {
		t.Fatal("the retired steer is still in flight: every later carrier claim skips it, and everything behind it")
	}
	if s.hasPendingUserSteering() {
		t.Fatal("the retired steer is back in the queue")
	}
}

// TestFailedSteeringSelectionWhoseRecordFailsStopsTheDrain: when the failure
// record itself cannot be appended, the steer goes back to the head of the
// queue and the drain stops there -- carrying on would pop the same steer
// again inside the turn. The steer lands like any failed append: out of the
// in-flight set, queued once, for the next drain.
func TestFailedSteeringSelectionWhoseRecordFailsStopsTheDrain(t *testing.T) {
	t.Parallel()
	s := newQueuePersistTestSession(t, t.TempDir())
	defer s.Close()
	serveSessionWithMutationStore(t, s)
	var refusals atomic.Int32
	s.clientMutationTranscriptAppend = func(turn schema.Turn) error {
		if turn.Kind == schema.TurnFailure && turn.ClientMutationID == "steer-bad-skill" {
			refusals.Add(1)
			return errors.New("injected: no space left on device")
		}
		return s.writeTranscriptDurableLocked(turn)
	}
	if _, err := s.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "running-turn",
		Input:            []appwire.InputItem{{Type: "text", Text: "do the thing"}},
	}); err != nil {
		t.Fatalf("start: %v", err)
	}
	for _, steer := range []appwire.TurnSteerParams{
		{ClientMutationID: "steer-bad-skill", Input: []appwire.InputItem{{Type: "skill", Name: "no-such-skill"}}},
		{ClientMutationID: "steer-behind", Input: []appwire.InputItem{{Type: "text", Text: "behind it"}}},
	} {
		if _, err := s.AcceptClientMutationSteer(steer); err != nil {
			t.Fatalf("steer %s: %v", steer.ClientMutationID, err)
		}
	}
	// Recording the turn's message drains the steering queue once.
	openAcceptedStart(t, s)

	if got := refusals.Load(); got != 1 {
		t.Fatalf("failure records attempted = %d in one drain, want 1: the drain re-popped the steer whose record failed", got)
	}
	if _, inFlight := s.steeringInFlightSample()["steer-bad-skill"]; inFlight {
		t.Fatal("the steer whose failure record did not land is still in flight")
	}
	s.mu.Lock()
	var queued []string
	for _, entry := range s.inbox.SteeringSnapshot() {
		queued = append(queued, entry.ClientMutationID)
	}
	s.mu.Unlock()
	if !slices.Equal(queued, []string{"steer-bad-skill", "steer-behind"}) {
		t.Fatalf("steering queue = %v after the drain, want both steers queued once, in order", queued)
	}
}

// TestCarrierProceedsWhenOnlyTheIncorporationWriteFails (#1389): the
// carrier's steer is appended to the transcript and only the store's
// incorporation write is refused. The steer IS delivered -- the model reads
// it -- so the carrier makes its model request rather than failing a turn
// whose steer is in the transcript, and the store's record catches up at the
// input's settle through the steering table.
func TestCarrierProceedsWhenOnlyTheIncorporationWriteFails(t *testing.T) {
	t.Parallel()
	adapter := newHeldLegAdapter()
	s := newTestSessionForEnvctx(t, withAdapter(adapter))
	if err := s.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	s.cfg.testOnly.steeringCarrierClaimed = func(string) {
		// The first store write after the claim is the incorporation mark.
		writes := 0
		s.clientMutations.Faults.BeforeEffectSnapshotRename = func() error {
			writes++
			if writes == 1 {
				return errors.New("injected: incorporation write refused")
			}
			return nil
		}
	}

	_, done := drainMidHeldLeg(context.Background(), t, s, adapter)
	close(adapter.release)
	if err := awaitInput(t, done); err != nil {
		t.Fatalf("ProcessInput: %v (the carrier failed a turn whose steer is in the transcript)", err)
	}
	if requests := adapter.Requests(); len(requests) != 2 || !requestContainsText(requests[1], "second pass") {
		t.Fatalf("provider requests = %d, want 2 with the second carrying the steer: it is in the transcript and the model must read it", len(requests))
	}
	snapshot := s.clientMutations.Snapshot()
	if _, still := snapshot.PendingExecutions["cm-drain-mid-leg"]; still {
		t.Fatal("the recorded steer is still pending after the input settled: nothing reconciled the failed incorporation write")
	}
	if record := snapshot.Journal["cm-drain-mid-leg"]; record.ExecutionState != "incorporated" {
		t.Fatalf("the recorded steer's journal reads %q, want incorporated", record.ExecutionState)
	}
	if _, inFlight := s.steeringInFlightSample()["cm-drain-mid-leg"]; inFlight {
		t.Fatal("the reconciled steer is still in flight")
	}
}

// runPendingInputOnEachWake is the daemon's serial input loop in miniature:
// each wake already delivered runs the pending input once, up to limit runs,
// and reports how many ran. It never waits: a wake the run under test did not
// arm is not answered.
func runPendingInputOnEachWake(t *testing.T, s *Session, wakes <-chan struct{}, limit int) (runs int) {
	t.Helper()
	for runs < limit {
		select {
		case <-wakes:
		default:
			return runs
		}
		runs++
		if _, _, err := s.ProcessPendingUserInput(context.Background(), nil); err != nil && !strings.Contains(err.Error(), "stays queued") {
			t.Fatalf("ProcessPendingUserInput on wake %d: %v", runs, err)
		}
	}
	return runs
}

// externalWake is the attach-time wake, the one external trigger a parked
// steer waits for: re-registering the pending-input wake fires it when
// runnable user steering is pending.
func externalWake(s *Session, wakes chan struct{}) {
	s.SetPendingUserInputWakeFunc(func() {
		select {
		case wakes <- struct{}{}:
		default:
		}
	})
}

// TestPersistentSteeringAppendFailureRunsOneCarrierPerExternalWake (round 11,
// M1): a steering append that fails without poisoning the writer -- ENOSPC
// before a byte lands, so the rollback succeeds -- and keeps failing. If the
// failure re-arms the wake itself, the daemon answers every wake with a
// carrier that fails again: an unbounded loop of failed turns with no pause.
// The contract: one carrier attempt per external wake; the failed drain parks
// the steer, runnable, and the next external wake -- attach, or any accepted
// client mutation -- carries it once the disk has room.
func TestPersistentSteeringAppendFailureRunsOneCarrierPerExternalWake(t *testing.T) {
	t.Parallel()
	adapter := newHeldLegAdapter()
	s := newTestSessionForEnvctx(t, withAdapter(adapter))
	refusal := refuseSteerAppends(s, "cm-drain-mid-leg")
	refusal.refuse.Store(true)
	wakes := make(chan struct{}, 64)
	externalWake(s, wakes)
	// The wakes before the claim are the drain's own acceptance-time wake.
	s.cfg.testOnly.steeringCarrierClaimed = func(string) { drainWakes(wakes) }
	if err := s.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}

	_, done := drainMidHeldLeg(context.Background(), t, s, adapter)
	close(adapter.release)
	if err := awaitInput(t, done); err == nil || !strings.Contains(err.Error(), "stays queued") {
		t.Fatalf("ProcessInput returned %v, want the carrier's failure", err)
	}
	// The daemon answers whatever the failure armed, bounded so a loop shows
	// as a count rather than a hang.
	runs := runPendingInputOnEachWake(t, s, wakes, 5)
	if runs != 0 || refusal.refusals.Load() != 1 {
		t.Fatalf("after the failed carrier: wake-driven runs=%d append attempts=%d, want 0 and 1: a failure that re-arms its own wake loops failed turns for as long as the disk is full", runs, refusal.refusals.Load())
	}
	if !s.hasPendingUserSteering() || s.State() != SessionIdle {
		t.Fatalf("queued=%v state=%q, want the steer parked runnable on an idle session", s.hasPendingUserSteering(), s.State())
	}

	// The disk has room again, and the next external wake carries the steer.
	refusal.refuse.Store(false)
	externalWake(s, wakes)
	if runs := runPendingInputOnEachWake(t, s, wakes, 5); runs != 1 {
		t.Fatalf("external wake runs = %d, want 1", runs)
	}
	if requests := adapter.Requests(); len(requests) != 2 || !requestContainsText(requests[1], "second pass") {
		t.Fatalf("provider requests = %d after the external wake, want 2 with the steer carried", len(requests))
	}
	if _, still := s.clientMutations.Snapshot().PendingExecutions["cm-drain-mid-leg"]; still {
		t.Fatal("the steer is still pending after it was carried")
	}
}

// TestFailedSelectionRecordParksTheSteerUntilTheNextExternalWake (round 11,
// M2): a steer whose skill selection fails and whose failure record cannot be
// appended goes back to the queue when the carrier exits; nothing is armed by
// the failure (the same contract as M1), the steer is runnable, and the next
// external wake records the failure and retires it.
func TestFailedSelectionRecordParksTheSteerUntilTheNextExternalWake(t *testing.T) {
	t.Parallel()
	s := newQueuePersistTestSession(t, t.TempDir())
	seen := recordEvents(s)
	defer func() {
		if t.Failed() {
			for _, ev := range seen() {
				switch ev.Kind {
				case events.EventWarning, events.EventError, events.EventTurnStarted, events.EventSteeringInjected, events.EventSessionEnd:
					t.Logf("event %v: %+v", ev.Kind, ev.Data)
				}
			}
		}
	}()
	if err := s.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	var refuse atomic.Bool
	refuse.Store(true)
	var refusals atomic.Int32
	s.clientMutationTranscriptAppend = func(turn schema.Turn) error {
		if refuse.Load() && turn.Kind == schema.TurnFailure && turn.ClientMutationID == "steer-bad-skill" {
			refusals.Add(1)
			return errors.New("injected: no space left on device")
		}
		return s.writeTranscriptDurableLocked(turn)
	}
	wakes := make(chan struct{}, 64)
	externalWake(s, wakes)
	if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-bad-skill",
		Input:            []appwire.InputItem{{Type: "skill", Name: "no-such-skill"}},
	}); err != nil {
		t.Fatalf("steer: %v", err)
	}
	// The acceptance woke; the daemon runs the carrier, which fails.
	if runs := runPendingInputOnEachWake(t, s, wakes, 5); runs != 1 || refusals.Load() != 1 {
		t.Fatalf("runs=%d failure records attempted=%d after the acceptance wake, want 1 and 1", runs, refusals.Load())
	}
	if state := s.clientMutations.Snapshot().PendingExecutions["steer-bad-skill"].ExecutionState; state != "accepted" || !s.hasPendingUserSteering() {
		t.Fatalf("state=%q queued=%v after the carrier exited, want accepted and queued", state, s.hasPendingUserSteering())
	}
	if _, inFlight := s.steeringInFlightSample()["steer-bad-skill"]; inFlight {
		t.Fatal("the steer is still in flight after the carrier exited")
	}
	if runs := runPendingInputOnEachWake(t, s, wakes, 5); runs != 0 {
		t.Fatalf("the failure armed %d wake(s); want none (one attempt per external wake)", runs)
	}

	// The disk has room again; the next external wake records the failure.
	refuse.Store(false)
	externalWake(s, wakes)
	if runs := runPendingInputOnEachWake(t, s, wakes, 5); runs != 1 {
		t.Fatalf("external wake runs = %d, want 1", runs)
	}
	snapshot := s.clientMutations.Snapshot()
	if _, still := snapshot.PendingExecutions["steer-bad-skill"]; still || snapshot.Journal["steer-bad-skill"].ExecutionState != "failed" {
		t.Fatalf("pending=%v journal=%q after the external wake, want retired as failed", still, snapshot.Journal["steer-bad-skill"].ExecutionState)
	}
}

// TestFailedRecordedSteerMarkRetriesAtTheNextWake (round 11, M3): a recorded
// steer whose incorporation mark the store refuses stays in flight, out of
// the queue; when the mark's retry fails too, the next wake retries it again
// -- and never re-queues a steer the transcript already holds.
func TestFailedRecordedSteerMarkRetriesAtTheNextWake(t *testing.T) {
	t.Parallel()
	s := newQueuePersistTestSession(t, t.TempDir())
	defer s.Close()
	serveSessionWithMutationStore(t, s)
	runningStartTurn(t, s, "running-turn", "do the thing")
	if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-recorded",
		Input:            []appwire.InputItem{{Type: "text", Text: "recorded"}},
	}); err != nil {
		t.Fatalf("steer: %v", err)
	}
	recordSteerWithFailedIncorporation(t, s, "steer-recorded")

	// The mark's first retry, at a wake, is refused too.
	s.clientMutations.Faults.BeforeEffectSnapshotRename = func() error {
		return errors.New("injected: store still refusing")
	}
	s.wakeForPendingSteering()
	s.clientMutations.Faults.BeforeEffectSnapshotRename = nil
	if state := s.clientMutations.Snapshot().PendingExecutions["steer-recorded"].ExecutionState; state != "accepted" {
		t.Fatalf("state=%q after the refused retry, want still accepted (unmarked)", state)
	}
	if recorded, inFlight := s.steeringInFlightSample()["steer-recorded"]; !inFlight || recorded != "incorporated" {
		t.Fatalf("inFlight=%v recorded=%q after the refused retry, want in flight and recorded as incorporated", inFlight, recorded)
	}
	if s.hasPendingUserSteering() {
		t.Fatal("the recorded steer was re-queued: it would be delivered a second time")
	}

	// The next wake -- here the acceptance of another steer -- retries the mark.
	if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-next",
		Input:            []appwire.InputItem{{Type: "text", Text: "next"}},
	}); err != nil {
		t.Fatalf("steer: %v", err)
	}
	snapshot := s.clientMutations.Snapshot()
	if _, still := snapshot.PendingExecutions["steer-recorded"]; still || snapshot.Journal["steer-recorded"].ExecutionState != "incorporated" {
		t.Fatalf("pending=%v journal=%q after the next wake, want marked incorporated", still, snapshot.Journal["steer-recorded"].ExecutionState)
	}
	if _, inFlight := s.steeringInFlightSample()["steer-recorded"]; inFlight {
		t.Fatal("the marked steer is still in flight")
	}
}

// recordFailedSelectionWithFailedRetirement takes the head steer, whose skill
// selection cannot be prepared, and consumes it with a store that refuses the
// retirement write: the failure turn is in the transcript, the store keeps the
// steer accepted, and it is in flight marked recorded.
func recordFailedSelectionWithFailedRetirement(t *testing.T, s *Session, clientMutationID string) {
	t.Helper()
	msg, ok := s.popSteeringHead()
	if !ok || msg.ClientMutationID != clientMutationID {
		t.Fatalf("popSteeringHead took %q (ok=%v), want %q", msg.ClientMutationID, ok, clientMutationID)
	}
	s.clientMutations.Faults.BeforeEffectSnapshotRename = func() error {
		return errors.New("injected: retirement write refused")
	}
	recorded := s.consumeSteeringMessage(msg)
	s.clientMutations.Faults.BeforeEffectSnapshotRename = nil
	if recorded != steeringRetired {
		t.Fatalf("consumeSteeringMessage = %v; this test wants the failure recorded and the steer retired", recorded)
	}
	if state := s.clientMutations.Snapshot().PendingExecutions[clientMutationID].ExecutionState; state != "accepted" {
		t.Fatalf("the steer reads %q, want accepted: the fault did not land on the retirement write", state)
	}
}

// TestRecordedSelectionFailureIsMarkedFailedNotIncorporated (round 11, M4):
// a skill-selection failure whose retirement write the store refused is
// recorded as a failure turn; the mark the store catches up with must be the
// failure's terminal state, not "incorporated".
func TestRecordedSelectionFailureIsMarkedFailedNotIncorporated(t *testing.T) {
	t.Parallel()
	s := newQueuePersistTestSession(t, t.TempDir())
	defer s.Close()
	serveSessionWithMutationStore(t, s)
	if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-bad-skill",
		Input:            []appwire.InputItem{{Type: "skill", Name: "no-such-skill"}},
	}); err != nil {
		t.Fatalf("steer: %v", err)
	}
	recordFailedSelectionWithFailedRetirement(t, s, "steer-bad-skill")

	// The next wake -- the acceptance of another steer -- writes the mark.
	if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-next",
		Input:            []appwire.InputItem{{Type: "text", Text: "next"}},
	}); err != nil {
		t.Fatalf("steer: %v", err)
	}
	snapshot := s.clientMutations.Snapshot()
	if _, still := snapshot.PendingExecutions["steer-bad-skill"]; still {
		t.Fatal("the recorded failure is still pending after the next wake")
	}
	if got := snapshot.Journal["steer-bad-skill"].ExecutionState; got != "failed" {
		t.Fatalf("the recorded selection failure's journal reads %q after the mark, want failed", got)
	}
}

// TestRestoreMarksARecordedSelectionFailureFailed (round 11, M4 at restore):
// the same failure, with the process dying before the retirement write.
func TestRestoreMarksARecordedSelectionFailureFailed(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	crashed := newQueuePersistTestSession(t, dir)
	id := crashed.ID()
	serveSession(t, crashed)
	if err := crashed.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	if _, err := crashed.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-bad-skill",
		Input:            []appwire.InputItem{{Type: "skill", Name: "no-such-skill"}},
	}); err != nil {
		t.Fatalf("steer: %v", err)
	}
	recordFailedSelectionWithFailedRetirement(t, crashed, "steer-bad-skill")
	crashed.Close()

	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()
	snapshot := restored.clientMutations.Snapshot()
	if _, still := snapshot.PendingExecutions["steer-bad-skill"]; still || restored.hasPendingUserSteering() {
		t.Fatalf("pending=%v queued=%v after restore, want the recorded failure retired", still, restored.hasPendingUserSteering())
	}
	if got := snapshot.Journal["steer-bad-skill"].ExecutionState; got != "failed" {
		t.Fatalf("the recorded selection failure's journal reads %q after restore, want failed", got)
	}
}

// TestCarrierProceedsWhenALaterSteerWasDeliveredBehindAFailedSelection (round
// 12): the head steer's skill selection fails and is retired; the drain goes
// on and delivers the steer behind it. The carrier must make its model
// request -- a steering turn is in the transcript that no request has read --
// and stand down only when the drain delivered nothing.
func TestCarrierProceedsWhenALaterSteerWasDeliveredBehindAFailedSelection(t *testing.T) {
	t.Parallel()
	adapter := newHeldLegAdapter()
	close(adapter.release) // every call answers at once
	s := newTestSessionForEnvctx(t, withAdapter(adapter))
	if err := s.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	wakes := make(chan struct{}, 64)
	externalWake(s, wakes)
	for _, steer := range []appwire.TurnSteerParams{
		{ClientMutationID: "steer-bad-skill", Input: []appwire.InputItem{{Type: "skill", Name: "no-such-skill"}}},
		{ClientMutationID: "steer-behind", Input: []appwire.InputItem{{Type: "text", Text: "carry me"}}},
	} {
		if _, err := s.AcceptClientMutationSteer(steer); err != nil {
			t.Fatalf("steer %s: %v", steer.ClientMutationID, err)
		}
	}
	drainWakes(wakes)
	if _, ran, err := s.ProcessPendingUserInput(context.Background(), nil); err != nil || !ran {
		t.Fatalf("the carrier: ran=%v err=%v", ran, err)
	}

	requests := adapter.Requests()
	if len(requests) != 1 || !requestContainsText(requests[0], "carry me") {
		t.Fatalf("provider requests = %d, want 1 carrying the delivered steer: it is in the transcript and no request has read it", len(requests))
	}
	snapshot := s.clientMutations.Snapshot()
	if _, still := snapshot.PendingExecutions["steer-behind"]; still || snapshot.Journal["steer-behind"].ExecutionState != "incorporated" {
		t.Fatalf("the delivered steer reads pending=%v journal=%q, want incorporated", still, snapshot.Journal["steer-behind"].ExecutionState)
	}
	if _, still := snapshot.PendingExecutions["steer-bad-skill"]; still || snapshot.Journal["steer-bad-skill"].ExecutionState != "failed" {
		t.Fatalf("the failed selection reads pending=%v journal=%q, want retired as failed", still, snapshot.Journal["steer-bad-skill"].ExecutionState)
	}
	if s.hasPendingUserSteering() {
		t.Fatal("steering is still queued after the carrier")
	}
}

// TestRefusedCarrierClaimParksTheSteerForTheNextExternalWake (round 12): the
// claim's write of ActiveTurnID is refused by the store. The steer stays
// accepted and queued, nothing arms a wake of its own (the same parking
// contract as a failed append), and the next external wake -- here the
// acceptance of an unrelated steer -- carries both.
func TestRefusedCarrierClaimParksTheSteerForTheNextExternalWake(t *testing.T) {
	t.Parallel()
	adapter := newHeldLegAdapter()
	close(adapter.release)
	s := newTestSessionForEnvctx(t, withAdapter(adapter))
	if err := s.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	wakes := make(chan struct{}, 64)
	externalWake(s, wakes)
	if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-first",
		Input:            []appwire.InputItem{{Type: "text", Text: "first"}},
	}); err != nil {
		t.Fatalf("steer: %v", err)
	}
	drainWakes(wakes)
	s.clientMutations.Faults.BeforeEffectSnapshotRename = func() error {
		return errors.New("injected: claim write refused")
	}
	if _, ran, err := s.ProcessPendingUserInput(context.Background(), nil); err != nil || ran {
		t.Fatalf("the wake with the claim refused: ran=%v err=%v, want a stand-down", ran, err)
	}
	s.clientMutations.Faults.BeforeEffectSnapshotRename = nil
	snapshot := s.clientMutations.Snapshot()
	if state := snapshot.PendingExecutions["steer-first"].ExecutionState; state != "accepted" || snapshot.ActiveTurnID != "" || !s.hasPendingUserSteering() {
		t.Fatalf("state=%q active=%q queued=%v after the refused claim, want accepted, no slot, queued", state, snapshot.ActiveTurnID, s.hasPendingUserSteering())
	}
	if runs := runPendingInputOnEachWake(t, s, wakes, 5); runs != 0 {
		t.Fatalf("the refused claim armed %d wake(s); want none", runs)
	}

	// An unrelated accepted mutation is the next external wake.
	if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-second",
		Input:            []appwire.InputItem{{Type: "text", Text: "second"}},
	}); err != nil {
		t.Fatalf("steer: %v", err)
	}
	if runs := runPendingInputOnEachWake(t, s, wakes, 5); runs != 1 {
		t.Fatalf("external wake runs = %d, want 1", runs)
	}
	if requests := adapter.Requests(); len(requests) != 1 || !requestContainsText(requests[0], "first") || !requestContainsText(requests[0], "second") {
		t.Fatalf("provider requests = %d, want 1 carrying both steers", len(requests))
	}
	if s.hasPendingUserSteering() {
		t.Fatal("steering is still queued after the external wake carried it")
	}
}

// TestRestoreFinalizesARecordedSteerCompactedOutOfHistory (round 13, M1): the
// carrier recorded its steer, the store's incorporation write failed, and a
// compaction then summarized the transcript past the steering turn before the
// process died. Restore's history starts at the summary (retainedFrom), but
// the full transcript index still holds the steer, and the transcript decides:
// the steer is finalized, not queued and delivered a second time. The
// compaction marker is written directly -- Compact folds through the context
// manager and keeps a history this short verbatim -- as the TurnSummary entry
// resume anchors on.
func TestRestoreFinalizesARecordedSteerCompactedOutOfHistory(t *testing.T) {
	t.Parallel()
	crashed := newTestSessionForEnvctx(t)
	dir, id := crashed.cfg.StateDir, crashed.ID()
	if err := crashed.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	if _, err := crashed.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-compacted",
		Input:            []appwire.InputItem{{Type: "text", Text: "recorded, then compacted past"}},
	}); err != nil {
		t.Fatalf("steer: %v", err)
	}
	recordSteerWithFailedIncorporation(t, crashed, "steer-compacted")
	summary := schema.NewTurn(schema.TurnSummary, llm.Assistant("compacted context"))
	crashed.recordTurn(summary, summary)
	_, entries, _, err := transcriptview.ReadTranscript(context.Background(), crashed.TranscriptPath(), "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscript: %v", err)
	}
	if n := len(entries); n < 2 || entries[n-1].Turn.Kind != schema.TurnSummary || entries[n-2].Turn.ClientMutationID != "steer-compacted" {
		t.Fatalf("transcript tail = %d entries, want the steering turn then the summary; this test is not in the state it means to be", n)
	}
	crashed.Close()

	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()
	restored.mu.Lock()
	inHistory := slices.ContainsFunc(restored.history, func(turn schema.Turn) bool { return turn.ClientMutationID == "steer-compacted" })
	restored.mu.Unlock()
	if inHistory {
		t.Fatal("the resumed history still holds the steering turn; the compaction did not cut it, so this test measures nothing")
	}
	snapshot := restored.clientMutations.Snapshot()
	if _, still := snapshot.PendingExecutions["steer-compacted"]; still || restored.hasPendingUserSteering() {
		t.Fatalf("pending=%v queued=%v after restore, want the recorded steer finalized: queued, it is delivered a second time", still, restored.hasPendingUserSteering())
	}
	if got := snapshot.Journal["steer-compacted"].ExecutionState; got != "incorporated" {
		t.Fatalf("the recorded steer's journal reads %q after restore, want incorporated", got)
	}
}

// TestRefusedLadderClaimRunsNoAutonomousTurnBehindIt (round 13, M2): the drain
// ladder's carrier claim is refused by the store while a job notification is
// pending and the notification turn's model makes a tool call. Measured at
// `b946b4ee8`: the notification turn ran and its tool round drained the steer
// under a turn id that was not the receipt's. Parked steering runs no
// autonomous turn behind it: the input settles with the steer queued, the
// notification stays pending for the daemon's own wake, and the next external
// wake carries the steer under its reserved id.
func TestRefusedLadderClaimRunsNoAutonomousTurnBehindIt(t *testing.T) {
	t.Parallel()
	adapter := newHeldLegAdapter()
	adapter.later = []func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.CommunicateResponse(false, "looking at the job") },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("done") },
	}
	s := newTestSessionForEnvctx(t, withAdapter(adapter))
	if err := s.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	claimed := false
	s.cfg.testOnly.steeringCarrierClaimed = func(string) { claimed = true }

	carrier, done := drainMidHeldLeg(context.Background(), t, s, adapter)
	s.enqueueJobNotification(delivery.JobNotification{JobID: "job_X", JobType: "shell", Status: "completed", OutputBytes: 42})
	// After the leg completes: popQueueHead writes (1), the carrier claim
	// writes (2). Refuse the claim alone.
	var writes atomic.Int32
	s.clientMutations.Faults.BeforeEffectSnapshotRename = func() error {
		if writes.Add(1) == 2 {
			return errors.New("injected: claim write refused")
		}
		return nil
	}
	close(adapter.release)
	err := awaitInput(t, done)
	s.clientMutations.Faults.BeforeEffectSnapshotRename = nil
	t.Logf("trace: ProcessInput err=%v store writes=%d carrier claimed=%v model calls=%d", err, writes.Load(), claimed, len(adapter.Requests()))
	if claimed {
		t.Fatal("the carrier claim landed; this measurement is not in the state it means to be")
	}
	s.mu.Lock()
	var owner string
	delivered := false
	for _, turn := range s.history {
		if turn.Kind == schema.TurnSteering && turn.ClientMutationID == "cm-drain-mid-leg" {
			delivered, owner = true, turn.OwningTurnID
		}
	}
	s.mu.Unlock()
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if delivered {
		t.Fatalf("an autonomous turn delivered the steer under %q; its receipt names %q", owner, carrier)
	}
	if got := len(adapter.Requests()); got != 1 {
		t.Fatalf("model calls = %d, want 1: an autonomous turn ran behind the refused claim", got)
	}
	if state := s.clientMutations.Snapshot().PendingExecutions["cm-drain-mid-leg"].ExecutionState; state != "accepted" || !s.hasPendingUserSteering() {
		t.Fatalf("state=%q queued=%v, want the steer parked accepted and queued", state, s.hasPendingUserSteering())
	}
	if s.peekNotifications() != 1 {
		t.Fatalf("pending notifications = %d, want the notification left for the daemon's own wake", s.peekNotifications())
	}

	// The next external wake carries the steer under its reserved id.
	wakes := make(chan struct{}, 64)
	externalWake(s, wakes)
	if runs := runPendingInputOnEachWake(t, s, wakes, 5); runs != 1 {
		t.Fatalf("external wake runs = %d, want 1", runs)
	}
	s.mu.Lock()
	for _, turn := range s.history {
		if turn.Kind == schema.TurnSteering && turn.ClientMutationID == "cm-drain-mid-leg" {
			owner = turn.OwningTurnID
		}
	}
	s.mu.Unlock()
	if owner != carrier {
		t.Fatalf("the steer was delivered under %q, want its receipt's %q", owner, carrier)
	}
}

// TestBufferedAcceptanceWakeDoesNotRetryAFailedInlineCarrier (round 13, M3):
// the steer's acceptance mid-turn arms the pending-input wake, which the daemon
// holds until the input ends. The inline carrier then fails. The buffered wake
// must not spend a second attempt on the failed steer: one attempt per external
// wake, and that wake was consumed by the attempt the ladder already made.
func TestBufferedAcceptanceWakeDoesNotRetryAFailedInlineCarrier(t *testing.T) {
	t.Parallel()
	adapter := newHeldLegAdapter()
	s := newTestSessionForEnvctx(t, withAdapter(adapter))
	refusal := refuseSteerAppends(s, "cm-drain-mid-leg")
	wakes := make(chan struct{}, 64)
	externalWake(s, wakes)
	s.cfg.testOnly.steeringCarrierClaimed = func(string) { refusal.refuse.Store(true) }
	if err := s.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}

	_, done := drainMidHeldLeg(context.Background(), t, s, adapter)
	close(adapter.release)
	if err := awaitInput(t, done); err == nil || !strings.Contains(err.Error(), "stays queued") {
		t.Fatalf("ProcessInput returned %v, want the carrier's failure", err)
	}
	// The daemon now answers the wake the acceptance buffered mid-turn.
	runs := runPendingInputOnEachWake(t, s, wakes, 5)
	t.Logf("trace: buffered wakes answered=%d append attempts=%d", runs, refusal.refusals.Load())
	if refusal.refusals.Load() != 1 {
		t.Fatalf("append attempts = %d after the buffered acceptance wake, want 1: that wake was spent by the inline attempt", refusal.refusals.Load())
	}

	// The disk has room again; a genuinely external wake carries the steer.
	refusal.refuse.Store(false)
	externalWake(s, wakes)
	if runs := runPendingInputOnEachWake(t, s, wakes, 5); runs != 1 {
		t.Fatalf("external wake runs = %d, want 1", runs)
	}
	if requests := adapter.Requests(); len(requests) != 2 || !requestContainsText(requests[1], "second pass") {
		t.Fatalf("provider requests = %d, want 2 with the steer carried", len(requests))
	}
}

// refuseTheNextCarrierClaimWrite arms the store to refuse the write of the next
// carrier claim, and that write alone.
func refuseTheNextCarrierClaimWrite(s *Session) {
	var claimOnce sync.Once
	s.cfg.testOnly.steeringCarrierClaiming = func() {
		claimOnce.Do(func() {
			s.clientMutations.Faults.BeforeEffectSnapshotRename = func() error {
				s.clientMutations.Faults.BeforeEffectSnapshotRename = nil
				return errors.New("injected: claim write refused")
			}
		})
	}
}

// steeringTurnOwner returns the OwningTurnID of the steering turn history
// holds for the client mutation, and whether one is there.
func steeringTurnOwner(s *Session, clientMutationID string) (owner string, delivered bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, turn := range s.history {
		if turn.Kind == schema.TurnSteering && turn.ClientMutationID == clientMutationID {
			owner, delivered = turn.OwningTurnID, true
		}
	}
	return owner, delivered
}

// TestRefusedLadderClaimKicksNoGoalContinuation (round 14): the ladder's
// carrier claim is refused with a goal active. The settle must not kick the
// goal's continuation -- its acceptance drains the parked steer under the
// continuation's fresh turn id -- and the goal is deferred, not dropped: the
// next external wake carries the steer under its reserved id, and the goal
// resumes at that input's settle.
func TestRefusedLadderClaimKicksNoGoalContinuation(t *testing.T) {
	t.Parallel()
	adapter := newHeldLegAdapter()
	s := newTestSessionForEnvctx(t, withAdapter(adapter))
	if err := s.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	if _, err := s.SetGoal(context.Background(), "finish the feature"); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	kicks := make(chan string, 8)
	s.SetKickFunc(func(prompt string) { kicks <- prompt })
	refuseTheNextCarrierClaimWrite(s)

	carrier, done := drainMidHeldLeg(context.Background(), t, s, adapter)
	close(adapter.release)
	if err := awaitInput(t, done); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := len(kicks); got != 0 {
		t.Fatalf("goal kicks after the refused claim = %d, want 0: the continuation's acceptance drains the parked steer under its own turn id", got)
	}
	if got := len(adapter.Requests()); got != 1 {
		t.Fatalf("model calls = %d, want 1: an autonomous turn ran behind the refused claim", got)
	}
	if _, delivered := steeringTurnOwner(s, "cm-drain-mid-leg"); delivered || !s.hasPendingUserSteering() {
		t.Fatalf("delivered=%v queued=%v, want the steer parked and queued", delivered, s.hasPendingUserSteering())
	}

	// The next external wake carries the steer under its reserved id, and the
	// goal resumes behind it.
	wakes := make(chan struct{}, 64)
	externalWake(s, wakes)
	if runs := runPendingInputOnEachWake(t, s, wakes, 5); runs != 1 {
		t.Fatalf("external wake runs = %d, want 1", runs)
	}
	if owner, delivered := steeringTurnOwner(s, "cm-drain-mid-leg"); !delivered || owner != carrier {
		t.Fatalf("delivered=%v owner=%q, want the steer delivered under its receipt's %q", delivered, owner, carrier)
	}
	if got := len(kicks) + len(adapter.Requests()) - 2; got < 1 {
		t.Fatalf("no goal continuation after the external wake: kicks=%d requests=%d; the goal was dropped, not deferred", len(kicks), len(adapter.Requests()))
	}
}

// TestRefusedLadderClaimHoldsADeferredContinuation (round 14): the goal's
// continuation was armed at an earlier tail of the same input, a notification
// turn interleaved, the steer arrived during it, and the tail after it cannot
// persist the carrier claim. The wrapper must hold the deferred continuation
// rather than run it into the parked steer.
func TestRefusedLadderClaimHoldsADeferredContinuation(t *testing.T) {
	t.Parallel()
	adapter := newHeldLegAdapter()
	adapter.holdCall = 2 // the notification turn's model call is the held one
	s := newTestSessionForEnvctx(t, withAdapter(adapter))
	if err := s.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	if _, err := s.SetGoal(context.Background(), "finish the feature"); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	kicks := make(chan string, 8)
	s.SetKickFunc(func(prompt string) { kicks <- prompt })
	s.enqueueJobNotification(delivery.JobNotification{JobID: "job_X", JobType: "shell", Status: "completed", OutputBytes: 42})
	refuseTheNextCarrierClaimWrite(s)

	// Leg 1 answers at once; tail 1 folds the goal gate and runs the
	// notification, whose call is held while the queue is drained as steering.
	_, done := drainMidHeldLeg(context.Background(), t, s, adapter)
	close(adapter.release)
	if err := awaitInput(t, done); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if owner, delivered := steeringTurnOwner(s, "cm-drain-mid-leg"); delivered {
		t.Fatalf("the deferred continuation ran into the parked steer and delivered it under %q", owner)
	}
	if got := len(adapter.Requests()); got != 2 {
		t.Fatalf("model calls = %d, want 2 (the leg and the notification turn): an autonomous turn ran behind the refused claim", got)
	}
	if got := len(kicks); got != 0 {
		t.Fatalf("goal kicks = %d, want 0 while steering is parked", got)
	}
	if !s.hasPendingUserSteering() {
		t.Fatal("the steer is not queued after the refused claim")
	}
}

// TestParkedSteeringRefusesADaemonNotificationTurn (round 14, #1453): a
// notification turn the daemon starts on its own wake, outside any drain
// ladder, would drain a parked steer as a passenger under the notification's
// turn id. The entry gate refuses autonomous turns while steering is parked,
// the way it refuses them while a question is pending; the notification stays
// queued and is delivered by the ladder behind the external wake's carrier.
func TestParkedSteeringRefusesADaemonNotificationTurn(t *testing.T) {
	t.Parallel()
	adapter := newHeldLegAdapter()
	close(adapter.release)
	s := newTestSessionForEnvctx(t, withAdapter(adapter))
	if err := s.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	wakes := make(chan struct{}, 64)
	externalWake(s, wakes)
	if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-parked",
		Input:            []appwire.InputItem{{Type: "text", Text: "parked"}},
	}); err != nil {
		t.Fatalf("steer: %v", err)
	}
	drainWakes(wakes)
	refuseTheNextCarrierClaimWrite(s)
	if _, ran, err := s.ProcessPendingUserInput(context.Background(), nil); err != nil || ran {
		t.Fatalf("the wake with the claim refused: ran=%v err=%v, want a stand-down", ran, err)
	}
	s.enqueueJobNotification(delivery.JobNotification{JobID: "job_X", JobType: "shell", Status: "completed", OutputBytes: 42})

	// The daemon's own notification wake.
	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("ProcessInputKind(EntryNotification): %v", err)
	}
	if owner, delivered := steeringTurnOwner(s, "steer-parked"); delivered {
		t.Fatalf("the daemon's notification turn delivered the parked steer under %q", owner)
	}
	if got := len(adapter.Requests()); got != 0 {
		t.Fatalf("model calls = %d, want 0: the notification turn ran while steering was parked", got)
	}
	if s.peekNotifications() != 1 {
		t.Fatalf("pending notifications = %d, want the notification kept for later", s.peekNotifications())
	}

	// The external wake carries the steer under its reserved id, and its
	// ladder delivers the notification behind it.
	externalWake(s, wakes)
	if runs := runPendingInputOnEachWake(t, s, wakes, 5); runs != 1 {
		t.Fatalf("external wake runs = %d, want 1", runs)
	}
	snapshot := s.clientMutations.Snapshot()
	owner, delivered := steeringTurnOwner(s, "steer-parked")
	if !delivered || owner != snapshot.Journal["steer-parked"].StableTurnID {
		t.Fatalf("delivered=%v owner=%q, want the steer delivered under its receipt's %q", delivered, owner, snapshot.Journal["steer-parked"].StableTurnID)
	}
	if s.peekNotifications() != 0 {
		t.Fatalf("pending notifications = %d after the external wake, want the ladder to have delivered it", s.peekNotifications())
	}
}

// TestUserTurnWhoseDrainFailedDoesNotReclaimTheSteerInline (round 15): a
// user turn's own boundary drain fails the steer's append; the turn goes on
// and completes normally, so the drain ladder reaches its carrier rung with
// the steer parked, queued and the rail open. The ladder must not claim the
// parked steer inline -- that is a second attempt within the input, the one
// the park exists to prevent -- and the next external wake carries it under
// its receipt's id.
func TestUserTurnWhoseDrainFailedDoesNotReclaimTheSteerInline(t *testing.T) {
	t.Parallel()
	adapter := newHeldLegAdapter()
	close(adapter.release)
	s := newTestSessionForEnvctx(t, withAdapter(adapter))
	if err := s.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	refusal := refuseSteerAppends(s, "steer-passenger")
	refusal.refuse.Store(true)
	wakes := make(chan struct{}, 64)
	externalWake(s, wakes)
	claimed := false
	s.cfg.testOnly.steeringCarrierClaimed = func(string) { claimed = true }
	accepted, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-passenger",
		Input:            []appwire.InputItem{{Type: "text", Text: "passenger"}},
	})
	if err != nil {
		t.Fatalf("steer: %v", err)
	}
	drainWakes(wakes)

	// The user's turn drains the steer at its acceptance; the append fails.
	if _, err := s.ProcessInput(context.Background(), "go", nil); err != nil {
		t.Fatalf("ProcessInput: %v (the ladder claimed the parked steer inline and the carrier failed)", err)
	}
	if claimed {
		t.Fatal("the drain ladder claimed the parked steer inline: a second attempt within the input")
	}
	if got := refusal.refusals.Load(); got != 1 {
		t.Fatalf("append attempts = %d within the input, want 1", got)
	}
	if got := len(adapter.Requests()); got != 1 {
		t.Fatalf("model calls = %d, want 1 (the user's turn alone)", got)
	}
	if state := s.clientMutations.Snapshot().PendingExecutions["steer-passenger"].ExecutionState; state != "accepted" || !s.hasPendingUserSteering() {
		t.Fatalf("state=%q queued=%v, want the steer parked accepted and queued", state, s.hasPendingUserSteering())
	}

	// The disk has room again; the next external wake carries the steer.
	refusal.refuse.Store(false)
	externalWake(s, wakes)
	if runs := runPendingInputOnEachWake(t, s, wakes, 5); runs != 1 {
		t.Fatalf("external wake runs = %d, want 1", runs)
	}
	if owner, delivered := steeringTurnOwner(s, "steer-passenger"); !delivered || owner != accepted.Receipt.TurnID {
		t.Fatalf("delivered=%v owner=%q, want the steer delivered under its receipt's %q", delivered, owner, accepted.Receipt.TurnID)
	}
}

func TestSteeringCarrierAfterIdleSetModelCarriesEnvironmentDiff(t *testing.T) {
	t.Parallel()
	launch := NewOpenAIProfile("gpt-5.4")
	switched := newAnthropicProfile("claude-opus-4-6")
	if launch.KnowledgeCutoff() == "" || switched.KnowledgeCutoff() == "" || launch.KnowledgeCutoff() == switched.KnowledgeCutoff() {
		t.Fatalf("fixture profiles need distinct cutoffs: %q vs %q", launch.KnowledgeCutoff(), switched.KnowledgeCutoff())
	}
	openaiAdapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("turn 1 done") })
	anthropicAdapter := newFakeAdapter("anthropic", func(llm.Request) llm.Response { return agenttest.FinalResponse("carrier done") })
	client := llm.NewClient()
	client.Register(openaiAdapter)
	client.Register(anthropicAdapter)
	sess := newSession(t,
		withClient(client),
		withProfile(launch),
		withDir(t.TempDir()),
		withConfig(SessionConfig{
			ResolveProfile: testResolver,
			testOnly:       testConfig{skipGitSnapshot: true, noSyncJobStore: true},
		}),
	)
	launchPrompt := sess.cachedSystemPrompt
	if err := sess.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}

	ctx := context.Background()
	if _, err := sess.ProcessInput(ctx, "turn 1", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if err := sess.SetModel("", "anthropic/claude-opus-4-6"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-idle-switch",
		Input:            []appwire.InputItem{{Type: "text", Text: "STEER_AFTER_IDLE_SET_MODEL_3f8a"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	if _, ran, err := sess.ProcessPendingUserInput(ctx, nil); err != nil || !ran {
		t.Fatalf("ProcessPendingUserInput: ran=%v err=%v", ran, err)
	}

	reqs := anthropicAdapter.Requests()
	if len(reqs) != 1 || reqs[0].Messages[0].Text() != launchPrompt {
		t.Fatalf("unexpected requests (%d) or mutated launch prompt", len(reqs))
	}
	envIdx, steerIdx := -1, -1
	for i, msg := range reqs[0].Messages {
		txt := msg.Text()
		if strings.Contains(txt, "<environment_context>") && strings.Contains(txt, "model: claude-opus-4-6") && strings.Contains(txt, "knowledge cutoff: "+switched.KnowledgeCutoff()) {
			envIdx = i
		}
		if strings.Contains(txt, "STEER_AFTER_IDLE_SET_MODEL_3f8a") {
			steerIdx = i
		}
	}
	if envIdx < 0 || steerIdx < 0 || envIdx >= steerIdx {
		t.Fatalf("expected <environment_context> with new model/cutoff before drained steering (envIdx=%d steerIdx=%d); messages=%+v", envIdx, steerIdx, reqs[0].Messages)
	}
}

func TestSteeringCarrierAfterRestoreIntoMovedDirCarriesCwdDiff(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	dirA := t.TempDir()
	dirB := t.TempDir()

	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("turn 1") }))
	s := newSession(t,
		withClient(client),
		withDir(dirA),
		withConfig(SessionConfig{
			StateDir: stateDir,
			testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true},
		}),
	)
	launchPrompt := s.cachedSystemPrompt
	if _, err := s.ProcessInput(context.Background(), "turn 1", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	id := s.ID()
	s.Close()

	meta, err := schema.LoadSessionMeta(stateDir, id)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	adapterB := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("carrier done") })
	clientB := llm.NewClient()
	clientB.Register(adapterB)
	restored, err := RestoreSessionFromMetaWithConfig(clientB, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dirB), meta, RestoreSessionConfig{
		StateDir: stateDir,
		testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer restored.Close()

	if _, err := restored.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-moved-dir",
		Input:            []appwire.InputItem{{Type: "text", Text: "STEER_AFTER_MOVED_DIR_9c4d"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	if _, ran, err := restored.ProcessPendingUserInput(context.Background(), nil); err != nil || !ran {
		t.Fatalf("ProcessPendingUserInput: ran=%v err=%v", ran, err)
	}
	reqs := adapterB.Requests()
	if len(reqs) != 1 || reqs[0].Messages[0].Text() != launchPrompt {
		t.Fatalf("unexpected requests (%d) or mutated launch prompt", len(reqs))
	}
	envIdx, steerIdx := -1, -1
	for i, msg := range reqs[0].Messages {
		txt := msg.Text()
		if strings.Contains(txt, "<environment_context>") && strings.Contains(txt, dirB) {
			envIdx = i
		}
		if strings.Contains(txt, "STEER_AFTER_MOVED_DIR_9c4d") {
			steerIdx = i
		}
	}
	if envIdx < 0 || steerIdx < 0 || envIdx >= steerIdx {
		t.Fatalf("expected <environment_context> with cwd %q before drained steering (envIdx=%d steerIdx=%d); messages=%+v", dirB, envIdx, steerIdx, reqs[0].Messages)
	}
}

// newResultToolSession builds a session exactly like newSession but returns
// NewSession's error instead of failing the test, so both a config-validation
// refusal and its passing counterpart can be observed.
func newResultToolSession(t *testing.T, profile *provider.Profile, cfg SessionConfig) (*Session, error) {
	t.Helper()
	return newResultToolSessionOn(t, profile, cfg, execenv.NewLocalExecutionEnvironment(t.TempDir()))
}

// newResultToolSessionOn is newResultToolSession over a caller-supplied
// environment, so a test can carry a sandbox policy.
func newResultToolSessionOn(t *testing.T, profile *provider.Profile, cfg SessionConfig, env execenv.ExecutionEnvironment) (*Session, error) {
	t.Helper()
	if cfg.MaxSubagentDepth == 0 {
		cfg.MaxSubagentDepth = 1
	}
	if cfg.AgentsDocPath == "" {
		cfg.AgentsDocPath = filepath.Join(t.TempDir(), "no-personal-AGENTS.md")
	}
	cfg.testOnly.skipGitSnapshot = true
	cfg.testOnly.minimalSystemPrompt = true
	cfg.testOnly.noSyncJobStore = true
	cfg.testOnly = sharingHostProbe(cfg.testOnly)
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	if profile.ConfiguredCheapModel() == "" {
		profile = withTestSessionNamer(client, profile)
	}
	return NewSession(client, profile, env, cfg)
}

// resultToolWrapperEnv gives a real local environment a kernel-sandbox wrapper,
// so the session sees a resolved sandbox policy.
type resultToolWrapperEnv struct {
	execenv.ExecutionEnvironment
	wrapper *sandbox.Wrapper
}

func (e resultToolWrapperEnv) KernelWrapper() *sandbox.Wrapper { return e.wrapper }

// resultToolSandboxWrapper builds a kernel wrapper for the given network
// policy, so a test can drive providerWebSearchEnabled's net-off branch.
func resultToolSandboxWrapper(t *testing.T, network bool) *sandbox.Wrapper {
	t.Helper()
	wrapper, err := sandbox.NewWrapper(sandbox.ResolvedPolicy{
		Mode:    sandbox.ModeRestricted,
		Network: network,
		Backend: sandbox.BackendBwrap,
	}, "/fake/bwrap", sandbox.SessionDirs{Scratch: "/fake/session-tmp"})
	if err != nil {
		t.Fatalf("sandbox.NewWrapper: %v", err)
	}
	return wrapper
}

// requireResultToolRejected asserts NewSession refuses cfg's ResultToolName with
// the collision refusal specifically: an error that names both the flag and the
// offending value. Asserting the message, not merely a non-nil error, keeps a
// probe from passing on an unrelated construction failure.
func requireResultToolRejected(t *testing.T, profile *provider.Profile, cfg SessionConfig) {
	t.Helper()
	sess, err := newResultToolSession(t, profile, cfg)
	if err == nil {
		sess.Close()
		t.Fatalf("NewSession accepted the colliding ResultToolName %q", cfg.ResultToolName)
	}
	if !strings.Contains(err.Error(), "--result-tool-name") {
		t.Fatalf("error %q does not name the --result-tool-name flag", err)
	}
	if !strings.Contains(err.Error(), cfg.ResultToolName) {
		t.Fatalf("error %q does not name the offending value %q", err, cfg.ResultToolName)
	}
}

// requireResultToolShape asserts the tool registered under name is the result
// tool — communicate's parameters survived the rename or adoption.
func requireResultToolShape(t *testing.T, sess *Session, name string) {
	t.Helper()
	reg := sess.reg.Get(name)
	if reg == nil {
		t.Fatalf("result tool %q not registered", name)
	}
	props, _ := reg.Definition.Parameters["properties"].(map[string]any)
	for _, want := range []string{"content", "next"} {
		if _, ok := props[want]; !ok {
			t.Fatalf("result tool %q lacks communicate's %q parameter: %v", name, want, props)
		}
	}
}

// TestNewSessionRejectsResultToolNameCollidingWithNativeTool pins issue #4218:
// a ResultToolName that names one of Evener's own tools must be refused at
// session construction, so no adoption, overwrite, or strip path can leave the
// session without a usable result tool. The cases cover one name from each
// registration group, including the groups that register around the result tool
// (ask_user, use_skill, the transcript and doctor tools) and the memory_ prefix
// that filterUnavailableMemoryTools strips.
func TestNewSessionRejectsResultToolNameCollidingWithNativeTool(t *testing.T) {
	memoryDir := t.TempDir()
	cases := []struct {
		name string
		cfg  SessionConfig
	}{
		{"file tool", SessionConfig{ResultToolName: "read_file"}},
		{"memory tool registered", SessionConfig{ResultToolName: "memory_write", MemoryStateRoot: memoryDir}},
		{"memory tool under disabled memory", SessionConfig{ResultToolName: "memory_write", DisableMemory: true}},
		{"reserved memory prefix, unregistered tool", SessionConfig{ResultToolName: "memory_future", DisableMemory: true}},
		{"job tool", SessionConfig{ResultToolName: "job_list"}},
		{"delegate", SessionConfig{ResultToolName: "delegate"}},
		{"worktree tool", SessionConfig{ResultToolName: "manage_worktree"}},
		{"task tool", SessionConfig{ResultToolName: "task_list"}},
		{"notes tool", SessionConfig{ResultToolName: "notes_read"}},
		{"ask_user on an interactive root", SessionConfig{ResultToolName: "ask_user"}},
		// ask_user's name carries name-keyed dispatch (registry normalization)
		// and restore semantics, so it is unusable even where no question tool
		// is registered.
		{"ask_user with no question tool registered", SessionConfig{ResultToolName: "ask_user", NonInteractive: true}},
		{"skill tool", SessionConfig{ResultToolName: "use_skill"}},
		{"transcript tool", SessionConfig{ResultToolName: "doctor_evener", StateDir: t.TempDir()}},
		{"compact tool", SessionConfig{ResultToolName: "compact_context"}},
		// One-shot runs drop ceremony tools after the result tool's collision
		// check, so their names must still be refused rather than adopted.
		{"one-shot notes_agent_set tool", SessionConfig{ResultToolName: "notes_agent_set", TurnEndsProcess: true}},
		{"one-shot notes_read tool", SessionConfig{ResultToolName: "notes_read", TurnEndsProcess: true}},
		{"one-shot urls_add tool", SessionConfig{ResultToolName: "urls_add", TurnEndsProcess: true}},
		{"one-shot urls_remove tool", SessionConfig{ResultToolName: "urls_remove", TurnEndsProcess: true}},
		{"one-shot manage_worktree tool", SessionConfig{ResultToolName: "manage_worktree", TurnEndsProcess: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			requireResultToolRejected(t, NewOpenAIProfile("gpt-5.2"), tc.cfg)
		})
	}
}

// TestNewSessionRejectsResultToolNameCollidingWithProviderWireName covers the
// provider-visible wire namespace: a name that exists only as a profile's
// rename of a registered tool (openai's exec_command for shell) is suppressed
// from the advertised list by rebuildToolDefsCache, so the session would have
// no usable result tool at all.
func TestNewSessionRejectsResultToolNameCollidingWithProviderWireName(t *testing.T) {
	cases := []struct {
		name    string
		profile *provider.Profile
		value   string
	}{
		{"openai shell alias", NewOpenAIProfile("gpt-5.2"), "exec_command"},
		{"openai grep alias", NewOpenAIProfile("gpt-5.2"), "grep_files"},
		{"google shell alias", newGeminiProfile("gemini-test"), "run_shell_command"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			requireResultToolRejected(t, tc.profile, SessionConfig{ResultToolName: tc.value})
		})
	}
}

// TestNewSessionRejectsResultToolNameOfProfileDeclaredTool covers a native name
// that only some provider profiles declare: list_dir rides with a google profile.
func TestNewSessionRejectsResultToolNameOfProfileDeclaredTool(t *testing.T) {
	requireResultToolRejected(t, newGeminiProfile("gemini-test"), SessionConfig{ResultToolName: "list_dir", StateDir: t.TempDir()})
}

func TestNewSessionAllowsWebSearchResultToolNameOnGoogle(t *testing.T) {
	sess, err := newResultToolSession(t, withWebSearch(newGeminiProfile("gemini-test"), true), SessionConfig{ResultToolName: "web_search", StateDir: t.TempDir()})
	if err != nil {
		t.Fatalf("NewSession refused ResultToolName=web_search on Google: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	requireResultToolShape(t, sess, "web_search")
}

// TestNewSessionRejectsResultToolNameOfProviderNativeWebSearch covers the name
// the protocol layer injects itself: a profile that serves provider-native web
// search makes the request carry a server-side web_search tool, and the
// anthropic protocol strips any function tool of that name first
// (llm/providers/anthropic/request.go), so a result tool renamed web_search is
// dropped from the request and the session cannot report.
func TestNewSessionRejectsResultToolNameOfProviderNativeWebSearch(t *testing.T) {
	cases := []struct {
		name    string
		profile *provider.Profile
	}{
		{"anthropic native search", withWebSearch(newAnthropicProfile("claude-test"), true)},
		{"responses native search", withWebSearch(NewOpenAIProfile("gpt-5.2"), true)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			requireResultToolRejected(t, tc.profile, SessionConfig{ResultToolName: "web_search"})
		})
	}
}

// TestNewSessionAllowsProviderNativeWebSearchNameOnChatCompletions is the
// precision control for the protocol half of the native reservation: chat
// completions injects no server-side web_search, so the name is free even when
// the row reports the capability.
func TestNewSessionAllowsProviderNativeWebSearchNameOnChatCompletions(t *testing.T) {
	profile := withWebSearch(newOpenAICompatProfile("openrouter", "openai/gpt-test", 0), true)
	sess, err := newResultToolSession(t, profile, SessionConfig{ResultToolName: "web_search"})
	if err != nil {
		t.Fatalf("NewSession refused a name on a protocol that injects no native tool: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	requireResultToolShape(t, sess, "web_search")
}

// TestNewSessionAllowsResultToolNameNoToolHolds is the precision control: the
// check is derived from what this session actually uses, so a name whose
// reservation is conditional on this session's configuration stays usable, and
// the accepted result tool is still communicate underneath.
func TestNewSessionAllowsResultToolNameNoToolHolds(t *testing.T) {
	cases := []struct {
		name string
		cfg  SessionConfig
	}{
		// memory_foo is usable while this session has memory.
		{"memory prefix while memory is bound", SessionConfig{ResultToolName: "memory_foo", MemoryStateRoot: t.TempDir()}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess, err := newResultToolSession(t, NewOpenAIProfile("gpt-5.2"), tc.cfg)
			if err != nil {
				t.Fatalf("NewSession refused a name this session does not use: %v", err)
			}
			t.Cleanup(func() { sess.Close() })
			requireResultToolShape(t, sess, tc.cfg.ResultToolName)
		})
	}
}

// TestNewSessionAllowsProviderNativeWebSearchNameWhenNetOff is the precision
// control for the provider-native reservation: with network egress denied,
// providerWebSearchEnabled (session_model_call.go) is false, so no server-side
// web_search is injected and the name is free.
func TestNewSessionAllowsProviderNativeWebSearchNameWhenNetOff(t *testing.T) {
	profile := withWebSearch(NewOpenAIProfile("gpt-5.2"), true)
	env := resultToolWrapperEnv{
		ExecutionEnvironment: execenv.NewLocalExecutionEnvironment(t.TempDir()),
		wrapper:              resultToolSandboxWrapper(t, false),
	}
	sess, err := newResultToolSessionOn(t, profile, SessionConfig{ResultToolName: "web_search"}, env)
	if err != nil {
		t.Fatalf("NewSession refused a name with native web search disabled by net=off: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	requireResultToolShape(t, sess, "web_search")
}

// TestNewSessionAllowsNonNativeResultToolName is the rename positive control: a
// ResultToolName that is not one of Evener's tools still renames the result
// tool, and the native tools stay intact.
func TestNewSessionAllowsNonNativeResultToolName(t *testing.T) {
	s := newSession(t, withConfig(SessionConfig{
		MaxSubagentDepth: 1,
		ResultToolName:   "respond",
		MemoryStateRoot:  t.TempDir(),
	}))
	requireResultToolShape(t, s, "respond")
	if s.reg.Get("memory_write") == nil {
		t.Fatal("renaming the result tool removed the native memory_write tool")
	}
}

// TestRestoreRefusesPersistedCollidingResultToolName pins the fail-closed
// restore behavior: a session persisted (before this fix) with a
// ResultToolName that collides is refused rather than resumed into a session
// with no usable result tool.
func TestRestoreRefusesPersistedCollidingResultToolName(t *testing.T) {
	meta := schema.SessionMeta{
		ID:        "restore-colliding-result-tool",
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Config:    (SessionConfig{ResultToolName: "memory_write", MemoryStateRoot: t.TempDir()}).toSnapshot(),
	}
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	profile := withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2"))
	restored, err := RestoreSessionFromMetaWithConfig(client, profile, execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{
		StateDir: t.TempDir(),
		testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	})
	if err == nil {
		restored.Close()
		t.Fatal("restore accepted a persisted colliding ResultToolName")
	}
	if !strings.Contains(err.Error(), "--result-tool-name") || !strings.Contains(err.Error(), "memory_write") {
		t.Fatalf("restore error %q does not name the flag and the offending value", err)
	}
}

// TestNewSessionRefusesEveryNameItsOwnRegistryRegisters is the drift guard. It
// derives the native name set from the real registration path — a session built
// with no override — rather than a hand-maintained list, then proves a session
// carrying each of those names as its ResultToolName is refused with the
// collision refusal. If a future intrinsic tool registers after the result
// tool, the corresponding probe succeeds and this test fails, so the ordering
// the fix relies on cannot rot silently.
func TestNewSessionRefusesEveryNameItsOwnRegistryRegisters(t *testing.T) {
	cases := []struct {
		name    string
		profile *provider.Profile
		memory  bool
	}{
		{"openai with memory", NewOpenAIProfile("gpt-5.2"), true},
		{"google", newGeminiProfile("gemini-test"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := SessionConfig{StateDir: t.TempDir()}
			if tc.memory {
				cfg.MemoryStateRoot = t.TempDir()
			}
			ref, err := newResultToolSession(t, tc.profile, cfg)
			if err != nil {
				t.Fatalf("reference session: %v", err)
			}
			t.Cleanup(func() { ref.Close() })
			names := ref.reg.Names()
			if len(names) < 20 {
				t.Fatalf("reference registry looks too small to be a drift guard: %v", names)
			}
			nameMap := tc.profile.ToolNameMap()
			for _, name := range names {
				if name == tool.DefaultResultToolName {
					continue
				}
				if name == "tool_search" {
					cfg.ResultToolName = name
					sess, err := newResultToolSession(t, tc.profile, cfg)
					if err != nil {
						t.Fatalf("NewSession refused ResultToolName=%q (expected precedence over discovery shim): %v", name, err)
					}
					requireResultToolShape(t, sess, name)
					if sess.hasDeferredToolsLocked() {
						t.Fatalf("ResultToolName=%q left tools deferred without discovery", name)
					}
					sess.Close()
					continue
				}
				cfg.ResultToolName = name
				requireResultToolRejected(t, tc.profile, cfg)
				// A registered tool's provider-visible alias is taken too.
				if wire, ok := nameMap[name]; ok && wire != name {
					cfg.ResultToolName = wire
					requireResultToolRejected(t, tc.profile, cfg)
				}
			}
		})
	}
}

// profilePlaceholderPointer identifies the executor
// toolcatalog.BuildProfileToolRegistry installs for profile definitions it
// seeds. Every placeholder uses that one executor (the named
// profilePlaceholderExecutor), so a registered tool whose
// Exec has this code pointer was never wired.
func profilePlaceholderPointer(t *testing.T) uintptr {
	t.Helper()
	reg, err := toolcatalog.BuildProfileToolRegistry([]llm.ToolDefinition{{Name: "placeholder_probe", Description: "placeholder probe"}})
	if err != nil {
		t.Fatal(err)
	}
	probe := reg.Get("placeholder_probe")
	if probe == nil || probe.Exec == nil {
		t.Fatal("BuildProfileToolRegistry did not seed the probe tool")
	}
	return reflect.ValueOf(probe.Exec).Pointer()
}

// TestResultToolAdvertisementHasNoUnwiredPlaceholder pins issue #4906: renaming
// the result tool must replace the canonical communicate registration, not
// leave it advertised alongside the configured name with the profile registry's
// placeholder executor. The default name keeps its canonical registration.
func TestResultToolAdvertisementHasNoUnwiredPlaceholder(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		cfg          SessionConfig
		wantResult   string
		absentResult string
	}{
		{"empty name keeps communicate", SessionConfig{}, tool.DefaultResultToolName, ""},
		{"explicit default keeps communicate", SessionConfig{ResultToolName: tool.DefaultResultToolName}, tool.DefaultResultToolName, ""},
		{"renamed result tool replaces communicate", SessionConfig{ResultToolName: "respond"}, "respond", tool.DefaultResultToolName},
	}
	placeholder := profilePlaceholderPointer(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sess, err := newResultToolSession(t, NewOpenAIProfile("gpt-5.2"), tc.cfg)
			if err != nil {
				t.Fatalf("NewSession: %v", err)
			}
			t.Cleanup(func() { sess.Close() })

			advertised := sess.ToolDefinitions()
			names := make(map[string]bool, len(advertised))
			for _, def := range advertised {
				names[def.Name] = true
			}
			if !names[tc.wantResult] {
				t.Fatalf("advertised tools do not include the configured result tool %q: %v", tc.wantResult, names)
			}
			if tc.absentResult != "" {
				if names[tc.absentResult] {
					t.Errorf("advertised tools include %q alongside the configured result tool %q", tc.absentResult, tc.wantResult)
				}
				if sess.reg.Get(tc.absentResult) != nil {
					t.Errorf("registry still holds %q alongside the configured result tool %q", tc.absentResult, tc.wantResult)
				}
			}
			requireResultToolShape(t, sess, tc.wantResult)
			for _, def := range advertised {
				if def.Name != tc.wantResult {
					continue
				}
				props, _ := def.Parameters["properties"].(map[string]any)
				for _, want := range []string{"content", "next"} {
					if _, ok := props[want]; !ok {
						t.Errorf("advertised result tool %q lacks communicate's %q parameter: %v", tc.wantResult, want, props)
					}
				}
				break
			}

			res := sess.reg.ExecuteCall(context.Background(), sess.currentEnv(), llm.ToolCallData{
				ID:        "result-tool-call",
				Name:      tc.wantResult,
				Arguments: json.RawMessage(`{"content":"advertised result tool","next":"send_and_end_turn","output":{"message":"","data":{},"artifacts":[]}}`),
			})
			if res.IsError {
				t.Fatalf("dispatching the configured result tool %q failed: %s", tc.wantResult, res.Output)
			}
			var body map[string]any
			if err := json.Unmarshal([]byte(res.Output), &body); err != nil {
				t.Fatalf("decode result tool output %q: %v", res.Output, err)
			}
			if body["accepted"] != true {
				t.Fatalf("result tool %q was not accepted: %v", tc.wantResult, body)
			}
			if !sess.communicated() {
				t.Fatalf("dispatching the configured result tool %q did not capture a result", tc.wantResult)
			}

			// The prompt's unavailable-provider-tool list compares profile tools
			// with the advertised set; the renamed result tool must not make the
			// canonical name look unavailable.
			data, _ := sess.buildPromptData(sess.currentEnv())
			if slices.Contains(data.UnavailableProfileToolNames, tool.DefaultResultToolName) {
				t.Errorf("prompt lists %q as an unavailable provider tool although the configured result tool is %q", tool.DefaultResultToolName, tc.wantResult)
			}

			canonicalByWire := make(map[string]string)
			for canonical, wire := range sess.profile.ToolNameMap() {
				canonicalByWire[wire] = canonical
			}
			for _, def := range advertised {
				canonical := def.Name
				if mapped, ok := canonicalByWire[def.Name]; ok {
					canonical = mapped
				}
				registered := sess.reg.Get(canonical)
				if registered == nil || registered.Exec == nil {
					t.Errorf("advertised tool %q has no registered executor", def.Name)
					continue
				}
				if reflect.ValueOf(registered.Exec).Pointer() == placeholder {
					t.Errorf("advertised tool %q keeps the profile registry's placeholder executor", def.Name)
				}
			}
		})
	}
}

// TestInvalidResultToolNameRefusesSession pins the configuration-error half of
// issue #4906's fix: ResultToolName is validated only when the result tool is
// registered, so a failed registration must refuse session construction rather
// than leave a session whose advertised set has no result tool at all.
func TestInvalidResultToolNameRefusesSession(t *testing.T) {
	t.Parallel()
	sess, err := newResultToolSession(t, NewOpenAIProfile("gpt-5.2"), SessionConfig{ResultToolName: "respond-result"})
	if err == nil {
		var names []string
		for _, def := range sess.ToolDefinitions() {
			names = append(names, def.Name)
		}
		sess.Close()
		t.Fatalf("NewSession accepted the invalid result tool name %q; advertised tools: %v", "respond-result", names)
	}
	if _, ok := errors.AsType[*llm.ConfigurationError](err); !ok {
		t.Fatalf("NewSession error is %T, want a *llm.ConfigurationError for the invalid tool name", err)
	}
}

// assertResultToolName checks the result tool name selected by a real session.
func assertResultToolName(t *testing.T, cfg SessionConfig, want string) {
	t.Helper()
	sess, err := newResultToolSession(t, NewOpenAIProfile("gpt-5.2"), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	if got := sess.resultToolName(); got != want {
		t.Fatalf("resultToolName = %q, want %q", got, want)
	}
}

func TestResultToolName_Default(t *testing.T) {
	t.Parallel()
	assertResultToolName(t, SessionConfig{}, "communicate")
}

func TestResultToolName_Custom(t *testing.T) {
	t.Parallel()
	assertResultToolName(t, SessionConfig{ResultToolName: "custom_result"}, "custom_result")
}

// TestResultToolName covers the resultToolName helper.
func TestResultToolName(t *testing.T) {
	t.Parallel()
	t.Run("default", func(t *testing.T) {
		assertResultToolName(t, SessionConfig{}, "communicate")
	})
	t.Run("custom", func(t *testing.T) {
		assertResultToolName(t, SessionConfig{ResultToolName: "custom_tool"}, "custom_tool")
	})
}

// TestCommunicate_ProfileOverridesPreservedByResultToolName catches adopting
// the default definition instead of the profile's schema when the tool is renamed.
func TestCommunicate_ProfileOverridesPreservedByResultToolName(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name          string
		replaceOutput bool
		decisions     []string
		fields        map[string]string
		required      []string
		output        string
		invalidOutput []string
	}{
		{
			name:          "no overrides",
			fields:        map[string]string{"message": "string", "data": "object", "artifacts": "array"},
			output:        `{"message":"structured-sentinel","data":{},"artifacts":[]}`,
			invalidOutput: []string{`{"wrong":true}`, `{"data":false}`},
		},
		{
			name:          "output replacement",
			replaceOutput: true,
			fields:        map[string]string{"plan": "string"},
			required:      []string{"plan"},
			output:        `{"plan":"plan-sentinel"}`,
			invalidOutput: []string{`{}`, `{"plan":42}`, `{"plan":"p","data":{}}`},
		},
		{
			name:          "allowed decisions",
			decisions:     []string{"approved", "rejected"},
			fields:        map[string]string{"message": "string", "data": "object", "artifacts": "array", "decision": "string"},
			required:      []string{"decision"},
			output:        `{"message":"","data":{},"artifacts":[],"decision":"approved"}`,
			invalidOutput: []string{`{"message":"","data":{},"artifacts":[]}`, `{"message":"","data":{},"artifacts":[],"decision":"unknown"}`},
		},
		{
			name:          "replacement and decisions",
			replaceOutput: true,
			decisions:     []string{"approved", "rejected"},
			fields:        map[string]string{"plan": "string", "decision": "string"},
			required:      []string{"plan", "decision"},
			output:        `{"plan":"plan-sentinel","decision":"approved"}`,
			invalidOutput: []string{`{"plan":"p"}`, `{"decision":"approved"}`, `{"plan":"p","decision":"unknown"}`},
		},
	}
	for _, name := range []string{"communicate", "respond"} {
		for _, tc := range cases {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				p := NewOpenAIProfile("gpt-5.2")
				if tc.replaceOutput {
					p = WithCommunicateOutputSchema(p, map[string]any{
						"type":                 "object",
						"additionalProperties": false,
						"properties":           map[string]any{"plan": map[string]any{"type": "string"}},
						"required":             []string{"plan"},
					})
				}
				p = WithAllowedDecisions(p, tc.decisions)
				before := mustJSON(t, p.ToolDefinitions())
				var output map[string]any
				if err := json.Unmarshal([]byte(tc.output), &output); err != nil {
					t.Fatal(err)
				}
				args := map[string]any{"content": "visible-sentinel", "next": "send_and_end_turn", "output": output}
				rawArgs := mustMarshalJSON(t, args)
				f := newFakeAdapter("openai", func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "result-schema", Name: name, Arguments: rawArgs, Type: "function"})
				})
				sess := newSession(t, withAdapter(f), withProfile(p), withConfig(SessionConfig{
					ResultToolName: name,
					AgentsDocPath:  filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
					testOnly:       testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
				}))
				registered := sess.reg.Get(name)
				if registered == nil || registered.Definition.Name != name {
					t.Fatalf("result tool %q not registered under its configured name", name)
				}
				assertResultToolOutputSchema(t, registered.Definition, tc.fields, tc.required, tc.decisions)
				if err := registered.Schema.Validate(args); err != nil {
					t.Errorf("valid output rejected: %v", err)
				}
				if err := registered.Schema.Validate(map[string]any{"content": "m", "next": "send_and_end_turn"}); err != nil {
					t.Errorf("wire schema requires optional output: %v", err)
				}
				for _, raw := range tc.invalidOutput {
					var invalid any
					if err := json.Unmarshal([]byte(raw), &invalid); err != nil {
						t.Fatal(err)
					}
					if err := registered.Schema.Validate(map[string]any{"content": "m", "next": "send_and_end_turn", "output": invalid}); err == nil {
						t.Errorf("invalid output accepted: %s", raw)
					}
				}
				// The interactive root uses the same schema as other roles.
				props := registered.Definition.Parameters["properties"].(map[string]any)
				if _, ok := props["end_reason"]; ok {
					t.Error("end_reason is still advertised")
				}
				after := mustJSON(t, p.ToolDefinitions())
				if before != after {
					t.Error("session registration mutated the canonical profile")
				}
				if t.Failed() {
					return
				}
				if _, err := sess.ProcessInput(context.Background(), "input-sentinel", nil); err != nil {
					t.Fatalf("ProcessInput: %v", err)
				}
				if !sess.communicated() || !reflect.DeepEqual(sess.communicateStructured(), output) {
					t.Fatalf("terminal structured output = %#v, want %#v", sess.communicateStructured(), output)
				}
				requests := f.Requests()
				if len(requests) != 1 {
					t.Fatalf("model requests = %d, want one accepted terminal result", len(requests))
				}
				var advertised *llm.ToolDefinition
				for _, def := range requests[0].Tools {
					if def.Name == name {
						if advertised != nil {
							t.Fatalf("result tool %q advertised twice", name)
						}
						advertised = &def
					}
				}
				if advertised == nil {
					t.Fatalf("result tool %q not advertised", name)
				}
				assertResultToolOutputSchema(t, *advertised, tc.fields, tc.required, tc.decisions)
			})
		}
	}
}

func assertResultToolOutputSchema(t *testing.T, def llm.ToolDefinition, fields map[string]string, required, decisions []string) {
	t.Helper()
	if slices.Contains(toStringSlice(def.Parameters["required"]), "output") {
		t.Error("output is required at the wire schema")
	}
	props, _ := def.Parameters["properties"].(map[string]any)
	output, _ := props["output"].(map[string]any)
	if output["type"] != "object" || output["additionalProperties"] != false {
		t.Errorf("output object constraints changed: %v", output)
	}
	outProps, _ := output["properties"].(map[string]any)
	if len(outProps) != len(fields) {
		t.Errorf("output properties = %v, want fields %v", outProps, fields)
	}
	for field, typ := range fields {
		prop, _ := outProps[field].(map[string]any)
		if prop["type"] != typ {
			t.Errorf("output.%s type = %v, want %s", field, prop["type"], typ)
		}
	}
	gotRequired := slices.Clone(toStringSlice(output["required"]))
	wantRequired := slices.Clone(required)
	slices.Sort(gotRequired)
	slices.Sort(wantRequired)
	if !slices.Equal(gotRequired, wantRequired) {
		t.Errorf("output.required = %v, want %v", gotRequired, wantRequired)
	}
	decision, _ := outProps["decision"].(map[string]any)
	if got := toStringSlice(decision["enum"]); !slices.Equal(got, decisions) {
		t.Errorf("decision enum = %v, want %v", got, decisions)
	}
}

func TestCommunicate_ResultToolNameWithoutProfileDefinition(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"communicate", "respond"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			reg := tool.NewRegistry()
			if err := registerCommunicateTool(reg, &toolDeps{resultToolName: func() string { return name }}); err != nil {
				t.Fatal(err)
			}
			registered := reg.Get(name)
			if registered == nil || registered.Definition.Name != name {
				t.Fatalf("fallback result tool %q not registered", name)
			}
			assertResultToolOutputSchema(t, registered.Definition,
				map[string]string{"message": "string", "data": "object", "artifacts": "array"},
				nil, nil)
		})
	}
}

func TestBuiltinReadTools_PopulateStructuredValueAndImageSourcePath(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	files := map[string]string{
		"alpha.go":     "package main\n// needle one\nfunc main() {}\n",
		"sub/beta.go":  "package sub\n// needle two\n// needle three\n",
		"notes.txt":    "line1\nline2\nline3\nline4\nline5\n",
		"ctx/lines.go": "before:10:colon\nneedle match\nafter\n",
		"large.txt":    strings.Repeat("0123456789abcdef\n", 4000),
	}
	for rel, body := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatalf("WriteFile %s: %v", rel, err)
		}
	}

	// Write a real valid PNG and a real valid PDF.
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, image.NewRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sample.png"), pngBuf.Bytes(), 0o644); err != nil {
		t.Fatalf("WriteFile sample.png: %v", err)
	}
	pdfBytes, _ := readFileMediaPDF(t, 2)
	if err := os.WriteFile(filepath.Join(dir, "sample.pdf"), pdfBytes, 0o644); err != nil {
		t.Fatalf("WriteFile sample.pdf: %v", err)
	}

	env := execenv.NewLocalExecutionEnvironment(dir)
	t.Cleanup(env.Cleanup)

	reg := tool.NewRegistry()
	deps := &toolDeps{readGuard: filetool.Tracker{TrackRead: func(string) {}, ReadBeforeWriteWarning: func(string) string { return "" }}}
	if err := registerFileTools(reg, deps); err != nil {
		t.Fatalf("registerFileTools: %v", err)
	}
	if err := registerShellTools(reg, nil, deps); err != nil {
		t.Fatalf("registerShellTools: %v", err)
	}
	if err := registerListingTools(reg, nil, deps); err != nil {
		t.Fatalf("registerListingTools: %v", err)
	}

	t.Run("glob populates paths and truncated without changing Output", func(t *testing.T) {
		res := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "glob1",
			Name:      "glob",
			Arguments: json.RawMessage(`{"pattern":"**/*.go"}`),
		})
		if res.IsError {
			t.Fatalf("glob error: %s", res.Output)
		}
		sv, ok := res.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("glob StructuredValue = %T (%#v), want map[string]any", res.StructuredValue, res.StructuredValue)
		}
		paths, ok := sv["paths"].([]string)
		if !ok {
			t.Fatalf("glob paths = %T (%#v), want []string", sv["paths"], sv["paths"])
		}
		if truncated, ok := sv["truncated"].(bool); !ok || truncated {
			t.Fatalf("glob truncated = %#v, want false", sv["truncated"])
		}
		wantOutput := strings.Join(paths, "\n")
		if res.Output != wantOutput {
			t.Fatalf("glob Output = %q, want byte-identical %q", res.Output, wantOutput)
		}
		sorted := slices.Clone(paths)
		slices.Sort(sorted)
		wantPaths := []string{
			filepath.Join(dir, "alpha.go"),
			filepath.Join(dir, filepath.FromSlash("ctx/lines.go")),
			filepath.Join(dir, filepath.FromSlash("sub/beta.go")),
		}
		if !slices.Equal(sorted, wantPaths) {
			t.Fatalf("glob paths = %v, want %v", sorted, wantPaths)
		}

		// Zero matches must return a non-nil slice so JSON marshals [] rather than null.
		noMatch := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "glob_empty",
			Name:      "glob",
			Arguments: json.RawMessage(`{"pattern":"**/*.doesnotexist"}`),
		})
		if noMatch.IsError {
			t.Fatalf("glob empty error: %s", noMatch.Output)
		}
		nsv := noMatch.StructuredValue.(map[string]any)
		if npaths, ok := nsv["paths"].([]string); !ok || npaths == nil || len(npaths) != 0 {
			t.Fatalf("glob empty paths = %#v, want non-nil empty []string", nsv["paths"])
		}
	})

	t.Run("list_dir populates entries and truncated without changing Output", func(t *testing.T) {
		res := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "ls1",
			Name:      "list_dir",
			Arguments: json.RawMessage(`{}`),
		})
		if res.IsError {
			t.Fatalf("list_dir error: %s", res.Output)
		}
		sv, ok := res.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("list_dir StructuredValue = %T, want map[string]any", res.StructuredValue)
		}
		entries, ok := sv["entries"].([]execenv.DirEntry)
		if !ok || len(entries) == 0 {
			t.Fatalf("list_dir entries = %T (%#v), want non-empty []execenv.DirEntry", sv["entries"], sv["entries"])
		}
		if truncated, ok := sv["truncated"].(bool); !ok || truncated {
			t.Fatalf("list_dir truncated = %#v, want false", sv["truncated"])
		}

		// Paginated list_dir with limit=1 must report truncated=true.
		paged := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "ls2",
			Name:      "list_dir",
			Arguments: json.RawMessage(`{"limit":1}`),
		})
		if paged.IsError {
			t.Fatalf("list_dir(limit=1) error: %s", paged.Output)
		}
		psv, ok := paged.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("list_dir(limit=1) StructuredValue = %T, want map[string]any", paged.StructuredValue)
		}
		pentries, ok := psv["entries"].([]execenv.DirEntry)
		if !ok || len(pentries) != 1 {
			t.Fatalf("list_dir(limit=1) entries = %#v, want len 1", psv["entries"])
		}
		if truncated, ok := psv["truncated"].(bool); !ok || !truncated {
			t.Fatalf("list_dir(limit=1) truncated = %#v, want true", psv["truncated"])
		}

		// Empty directory must return a non-nil slice so JSON marshals [] rather than null.
		emptySub := filepath.Join(dir, "empty_sub")
		if err := os.MkdirAll(emptySub, 0o755); err != nil {
			t.Fatal(err)
		}
		emptyList := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "ls_empty",
			Name:      "list_dir",
			Arguments: json.RawMessage(`{"path":"empty_sub"}`),
		})
		if emptyList.IsError {
			t.Fatalf("list_dir empty error: %s", emptyList.Output)
		}
		esv := emptyList.StructuredValue.(map[string]any)
		if eentries, ok := esv["entries"].([]execenv.DirEntry); !ok || eentries == nil || len(eentries) != 0 {
			t.Fatalf("list_dir empty entries = %#v, want non-nil empty []execenv.DirEntry", esv["entries"])
		}
	})

	t.Run("grep populates matches and truncated across all output modes", func(t *testing.T) {
		// 1. content mode (multi-file)
		wantRaw, err := env.Grep(t.Context(), "needle", "", "", false, execenv.DefaultGrepMaxResults, "content", 0)
		if err != nil {
			t.Fatalf("env.Grep: %v", err)
		}
		res := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "grep_content",
			Name:      "grep",
			Arguments: json.RawMessage(`{"pattern":"needle","output_mode":"content"}`),
		})
		if res.IsError {
			t.Fatalf("grep content error: %s", res.Output)
		}
		if res.Output != wantRaw {
			t.Fatalf("grep content Output = %q, want byte-identical %q", res.Output, wantRaw)
		}
		sv := res.StructuredValue.(map[string]any)
		matches, ok := sv["matches"].([]tool.GrepMatch)
		if !ok {
			t.Fatalf("grep matches = %T, want []tool.GrepMatch", sv["matches"])
		}
		wantMatches := []tool.GrepMatch{
			{Path: "alpha.go", Line: 2, Text: "// needle one"},
			{Path: filepath.FromSlash("ctx/lines.go"), Line: 2, Text: "needle match"},
			{Path: filepath.FromSlash("sub/beta.go"), Line: 2, Text: "// needle two"},
			{Path: filepath.FromSlash("sub/beta.go"), Line: 3, Text: "// needle three"},
		}
		if !reflect.DeepEqual(matches, wantMatches) {
			t.Fatalf("grep content matches = %#v, want %#v", matches, wantMatches)
		}
		if sv["truncated"] != false {
			t.Fatalf("grep content truncated = %#v, want false", sv["truncated"])
		}

		// 2. content mode with max_results truncation
		capped := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "grep_cap",
			Name:      "grep",
			Arguments: json.RawMessage(`{"pattern":"needle","max_results":2}`),
		})
		csv := capped.StructuredValue.(map[string]any)
		if csv["truncated"] != true {
			t.Fatalf("grep capped truncated = %#v, want true", csv["truncated"])
		}
		if len(csv["matches"].([]tool.GrepMatch)) != 2 {
			t.Fatalf("grep capped len = %d, want 2", len(csv["matches"].([]tool.GrepMatch)))
		}

		// 3. single-file content mode with context_lines
		single := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "grep_single",
			Name:      "grep",
			Arguments: json.RawMessage(`{"pattern":"needle","path":"ctx/lines.go","context_lines":1}`),
		})
		ssv := single.StructuredValue.(map[string]any)
		wantSingle := []tool.GrepMatch{
			{Path: "ctx/lines.go", Line: 1, Text: "before:10:colon", IsContext: true},
			{Path: "ctx/lines.go", Line: 2, Text: "needle match"},
			{Path: "ctx/lines.go", Line: 3, Text: "after", IsContext: true},
		}
		if !reflect.DeepEqual(ssv["matches"], wantSingle) {
			t.Fatalf("grep single-file matches = %#v, want %#v", ssv["matches"], wantSingle)
		}

		// 3b. multi-file content mode with context_lines where context text contains ":10:"
		multiCtx := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "grep_multi_ctx",
			Name:      "grep",
			Arguments: json.RawMessage(`{"pattern":"needle match","context_lines":1}`),
		})
		mcsv := multiCtx.StructuredValue.(map[string]any)
		wantMultiCtx := []tool.GrepMatch{
			{Path: filepath.FromSlash("ctx/lines.go"), Line: 1, Text: "before:10:colon", IsContext: true},
			{Path: filepath.FromSlash("ctx/lines.go"), Line: 2, Text: "needle match"},
			{Path: filepath.FromSlash("ctx/lines.go"), Line: 3, Text: "after", IsContext: true},
		}
		if !reflect.DeepEqual(mcsv["matches"], wantMultiCtx) {
			t.Fatalf("grep multi-file context matches = %#v, want %#v", mcsv["matches"], wantMultiCtx)
		}

		// 4. files_with_matches mode
		fwm := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "grep_files",
			Name:      "grep",
			Arguments: json.RawMessage(`{"pattern":"needle","output_mode":"files_with_matches"}`),
		})
		fsv := fwm.StructuredValue.(map[string]any)
		wantFiles := []tool.GrepMatch{
			{Path: "alpha.go"},
			{Path: filepath.FromSlash("ctx/lines.go")},
			{Path: filepath.FromSlash("sub/beta.go")},
		}
		if !reflect.DeepEqual(fsv["matches"], wantFiles) {
			t.Fatalf("grep files_with_matches = %#v, want %#v", fsv["matches"], wantFiles)
		}

		// 5. count mode (multi-file and single-file)
		cnt := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "grep_count",
			Name:      "grep",
			Arguments: json.RawMessage(`{"pattern":"needle","output_mode":"count"}`),
		})
		cntSV := cnt.StructuredValue.(map[string]any)
		wantCounts := []tool.GrepMatch{
			{Path: "alpha.go", Count: 1},
			{Path: filepath.FromSlash("ctx/lines.go"), Count: 1},
			{Path: filepath.FromSlash("sub/beta.go"), Count: 2},
		}
		if !reflect.DeepEqual(cntSV["matches"], wantCounts) {
			t.Fatalf("grep count = %#v, want %#v", cntSV["matches"], wantCounts)
		}

		singleCnt := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "grep_count_single",
			Name:      "grep",
			Arguments: json.RawMessage(`{"pattern":"needle","path":"sub/beta.go","output_mode":"count"}`),
		})
		scSV := singleCnt.StructuredValue.(map[string]any)
		wantSingleCnt := []tool.GrepMatch{{Path: "sub/beta.go", Count: 2}}
		if !reflect.DeepEqual(scSV["matches"], wantSingleCnt) {
			t.Fatalf("grep single count = %#v, want %#v", scSV["matches"], wantSingleCnt)
		}
	})

	t.Run("read_file text populates path, content, offset, truncated and preserves Output", func(t *testing.T) {
		wantFull, _, err := env.ReadFileRichCtx(t.Context(), "notes.txt", nil, nil)
		if err != nil {
			t.Fatalf("ReadFileRichCtx: %v", err)
		}
		res := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "rf_full",
			Name:      "read_file",
			Arguments: json.RawMessage(`{"file_path":"notes.txt"}`),
		})
		if res.IsError {
			t.Fatalf("read_file error: %s", res.Output)
		}
		if res.Output != wantFull {
			t.Fatalf("read_file Output = %q, want byte-identical %q", res.Output, wantFull)
		}
		sv, ok := res.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("read_file StructuredValue = %T, want map[string]any", res.StructuredValue)
		}
		if sv["path"] != "notes.txt" || sv["content"] != wantFull || sv["offset"] != 1 || sv["truncated"] != false || sv["numbered"] != true || sv["start_line"] != 1 || sv["end_line"] != 5 {
			t.Fatalf("read_file full StructuredValue = %#v", sv)
		}

		off, lim := 2, 2
		wantWin, _, err := env.ReadFileRichCtx(t.Context(), "notes.txt", &off, &lim)
		if err != nil {
			t.Fatalf("ReadFileRichCtx window: %v", err)
		}
		win := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "rf_win",
			Name:      "read_file",
			Arguments: json.RawMessage(`{"file_path":"notes.txt","offset":2,"limit":2}`),
		})
		if win.Output != wantWin {
			t.Fatalf("read_file window Output = %q, want byte-identical %q", win.Output, wantWin)
		}
		wsv := win.StructuredValue.(map[string]any)
		if wsv["path"] != "notes.txt" || wsv["content"] != wantWin || wsv["offset"] != 2 || wsv["truncated"] != false {
			t.Fatalf("read_file window StructuredValue = %#v", wsv)
		}

		wantLarge, _, err := env.ReadFileRichCtx(t.Context(), "large.txt", nil, nil)
		if err != nil {
			t.Fatalf("ReadFileRichCtx large: %v", err)
		}
		large := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "rf_large",
			Name:      "read_file",
			Arguments: json.RawMessage(`{"file_path":"large.txt"}`),
		})
		if large.Output != wantLarge {
			t.Fatalf("read_file large Output mismatch")
		}
		lsv := large.StructuredValue.(map[string]any)
		if lsv["path"] != "large.txt" || lsv["content"] != wantLarge || lsv["offset"] != 1 || lsv["truncated"] != true {
			t.Fatalf("read_file large StructuredValue truncated=%#v offset=%#v path=%#v", lsv["truncated"], lsv["offset"], lsv["path"])
		}
	})

	t.Run("read_file PNG and PDF populate ImageSourcePath", func(t *testing.T) {
		imgRes := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "rf_png",
			Name:      "read_file",
			Arguments: json.RawMessage(`{"file_path":"sample.png"}`),
		})
		if imgRes.IsError {
			t.Fatalf("read_file PNG error: %s", imgRes.Output)
		}
		if len(imgRes.ImageData) == 0 || imgRes.ImageMediaType != "image/png" {
			t.Fatalf("PNG image fields = len:%d media:%q", len(imgRes.ImageData), imgRes.ImageMediaType)
		}
		if imgRes.ImageSourcePath != "sample.png" {
			t.Fatalf("PNG ImageSourcePath = %q, want %q", imgRes.ImageSourcePath, "sample.png")
		}

		pdfRes := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "rf_pdf",
			Name:      "read_file",
			Arguments: json.RawMessage(`{"file_path":"sample.pdf","pages":"1-2"}`),
		})
		if pdfRes.IsError {
			t.Fatalf("read_file PDF error: %s", pdfRes.Output)
		}
		if len(pdfRes.ImageData) == 0 || pdfRes.ImageMediaType != "application/pdf" {
			t.Fatalf("PDF image fields = len:%d media:%q", len(pdfRes.ImageData), pdfRes.ImageMediaType)
		}
		if pdfRes.ImageSourcePath != "sample.pdf" {
			t.Fatalf("PDF ImageSourcePath = %q, want %q", pdfRes.ImageSourcePath, "sample.pdf")
		}
		if !readhistory.ComparableReadResult(&pdfRes) {
			t.Fatalf("registered PDF read is not comparable: %+v", pdfRes)
		}
		pdfRead := readhistory.ReadFromResult(&pdfRes)
		if pdfRead.Pages != "1-2" {
			t.Fatalf("registered PDF ReadFromResult Pages = %q, want %q", pdfRead.Pages, "1-2")
		}
		if want := sha256.Sum256(pdfRes.ImageData); pdfRead.Content != want {
			t.Fatalf("registered PDF ReadFromResult Content = %x, want sha256 of ImageData %x", pdfRead.Content, want)
		}
	})

	t.Run("grep_search structured rows preserve dated filenames with hyphens and context lines", func(t *testing.T) {
		datedDir := t.TempDir()
		datedBody := "line1\nline2\nbefore-ctx\nneedle-hit\nafter-ctx\nline6\n"
		if err := os.WriteFile(filepath.Join(datedDir, "report-2026-12.txt"), []byte(datedBody), 0o600); err != nil {
			t.Fatalf("write dated file: %v", err)
		}
		datedEnv := execenv.NewLocalExecutionEnvironment(datedDir)
		res := reg.ExecuteCall(t.Context(), datedEnv, llm.ToolCallData{
			ID:        "grep_dated",
			Name:      "grep",
			Arguments: json.RawMessage(`{"pattern":"needle-hit","context_lines":1}`),
		})
		if res.IsError {
			t.Fatalf("grep_search error: %s", res.Output)
		}
		sv := res.StructuredValue.(map[string]any)
		matches := sv["matches"].([]tool.GrepMatch)
		want := []tool.GrepMatch{
			{Path: "report-2026-12.txt", Line: 3, Text: "before-ctx", IsContext: true},
			{Path: "report-2026-12.txt", Line: 4, Text: "needle-hit", IsContext: false},
			{Path: "report-2026-12.txt", Line: 5, Text: "after-ctx", IsContext: true},
		}
		if !reflect.DeepEqual(matches, want) {
			t.Fatalf("grep_search dated filename matches = %#v, want %#v (raw output=%q)", matches, want, res.Output)
		}
	})

	t.Run("grep_search reports truncated=true when an oversized file over 16 MiB is skipped", func(t *testing.T) {
		overDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(overDir, "small.txt"), []byte("nothing here\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		bigPath := filepath.Join(overDir, "huge.log")
		f, err := os.Create(bigPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Truncate((16 << 20) + 4096); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		if _, err := f.WriteAt([]byte("secret_only_in_huge_log\n"), 0); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		_ = f.Close()

		overEnv := execenv.NewLocalExecutionEnvironment(overDir)
		res := reg.ExecuteCall(t.Context(), overEnv, llm.ToolCallData{
			ID:        "grep_oversized",
			Name:      "grep",
			Arguments: json.RawMessage(`{"pattern":"secret_only_in_huge_log"}`),
		})
		if res.IsError {
			t.Fatalf("grep oversized error: %s", res.Output)
		}
		sv, ok := res.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("grep oversized StructuredValue = %T, want map[string]any", res.StructuredValue)
		}
		if sv["truncated"] != true {
			t.Fatalf("grep oversized StructuredValue[truncated] = %#v, want true (output=%q)", sv["truncated"], res.Output)
		}
	})

	t.Run("read_file sets truncated=true when long lines are clamped within the window", func(t *testing.T) {
		longDir := t.TempDir()
		longLine := strings.Repeat("a", 2500) + "\n"
		if err := os.WriteFile(filepath.Join(longDir, "minified.js"), []byte(longLine), 0o600); err != nil {
			t.Fatal(err)
		}
		longEnv := execenv.NewLocalExecutionEnvironment(longDir)
		res := reg.ExecuteCall(t.Context(), longEnv, llm.ToolCallData{
			ID:        "rf_clamped_line",
			Name:      "read_file",
			Arguments: json.RawMessage(`{"file_path":"minified.js"}`),
		})
		if res.IsError {
			t.Fatalf("read_file clamped error: %s", res.Output)
		}
		sv, ok := res.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("read_file clamped StructuredValue = %T, want map[string]any", res.StructuredValue)
		}
		if sv["truncated"] != true {
			t.Fatalf("read_file clamped StructuredValue[truncated] = %#v, want true", sv["truncated"])
		}
	})

	t.Run("grep_search bounds single matching line whose JSON encoding exceeds 2 MiB", func(t *testing.T) {
		const maxEncodedBytes = 2 << 20
		escDir := t.TempDir()
		// 400 KiB of '<' fits easily under grep's 16 MiB file cap and 8 MiB
		// retained-output cap, but expands 6x (\u003c) to ~2.4 MiB in json.Marshal.
		body := "needle_big_json " + strings.Repeat("<", 400_000) + "\n"
		if err := os.WriteFile(filepath.Join(escDir, "escaped.txt"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		escEnv := execenv.NewLocalExecutionEnvironment(escDir)
		res := reg.ExecuteCall(t.Context(), escEnv, llm.ToolCallData{
			ID:        "grep_encoded_cap",
			Name:      "grep",
			Arguments: json.RawMessage(`{"pattern":"needle_big_json","output_mode":"content"}`),
		})
		if res.IsError {
			t.Fatalf("grep encoded cap error: %s", res.Output)
		}
		sv, ok := res.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("grep encoded cap StructuredValue = %T, want map[string]any", res.StructuredValue)
		}
		if sv["truncated"] != true {
			t.Fatalf("grep encoded cap StructuredValue[truncated] = %#v, want true", sv["truncated"])
		}
		matches, ok := sv["matches"].([]tool.GrepMatch)
		if !ok || len(matches) != 1 {
			t.Fatalf("grep encoded cap matches = %#v, want 1 truncated match", sv["matches"])
		}
		if matches[0].Path != "escaped.txt" || matches[0].Line != 1 {
			t.Fatalf("grep encoded cap match meta = path:%q line:%d, want escaped.txt:1", matches[0].Path, matches[0].Line)
		}
		encoded, err := json.Marshal(sv)
		if err != nil {
			t.Fatalf("json.Marshal(sv): %v", err)
		}
		if len(encoded) > maxEncodedBytes {
			t.Fatalf("encoded StructuredValue len = %d, want at most %d", len(encoded), maxEncodedBytes)
		}

		// Oversized leading context line followed by a small matching directive:
		// shortening row 0 must charge the budget and continue collecting row 1.
		bundleDir := t.TempDir()
		bundleBody := strings.Repeat("a", 3<<20) + "\n//# sourceMappingURL=app.js.map\n"
		if err := os.WriteFile(filepath.Join(bundleDir, "bundle.js"), []byte(bundleBody), 0o600); err != nil {
			t.Fatal(err)
		}
		bundleEnv := execenv.NewLocalExecutionEnvironment(bundleDir)
		t.Cleanup(bundleEnv.Cleanup)
		wantBundleRaw, err := bundleEnv.Grep(t.Context(), "sourceMappingURL", "", "", false, execenv.DefaultGrepMaxResults, "content", 1)
		if err != nil {
			t.Fatalf("bundleEnv.Grep: %v", err)
		}
		ctxRes := reg.ExecuteCall(t.Context(), bundleEnv, llm.ToolCallData{
			ID:        "grep_oversized_ctx_then_match",
			Name:      "grep",
			Arguments: json.RawMessage(`{"pattern":"sourceMappingURL","output_mode":"content","context_lines":1}`),
		})
		if ctxRes.IsError {
			t.Fatalf("grep oversized context error: %s", ctxRes.Output)
		}
		if ctxRes.FullOutput != wantBundleRaw {
			t.Fatalf("grep oversized context FullOutput mismatch (len=%d, want %d)", len(ctxRes.FullOutput), len(wantBundleRaw))
		}
		ctxSV := ctxRes.StructuredValue.(map[string]any)
		if ctxSV["truncated"] != true {
			t.Fatalf("grep oversized context StructuredValue[truncated] = %#v, want true", ctxSV["truncated"])
		}
		ctxMatches, ok := ctxSV["matches"].([]tool.GrepMatch)
		if !ok || len(ctxMatches) != 2 {
			t.Fatalf("grep oversized context matches len = %d, want 2 (context + directive)", len(ctxMatches))
		}
		if ctxMatches[0].Path != "bundle.js" || ctxMatches[0].Line != 1 || !ctxMatches[0].IsContext {
			t.Fatalf("row 0 = %+v, want bundle.js:1 context", ctxMatches[0])
		}
		wantDirective := tool.GrepMatch{Path: "bundle.js", Line: 2, Text: "//# sourceMappingURL=app.js.map"}
		if ctxMatches[1] != wantDirective {
			t.Fatalf("row 1 = %+v, want %+v", ctxMatches[1], wantDirective)
		}
		ctxEncoded, err := json.Marshal(ctxSV)
		if err != nil {
			t.Fatalf("json.Marshal(ctxSV): %v", err)
		}
		if len(ctxEncoded) > maxEncodedBytes {
			t.Fatalf("encoded ctxSV len = %d, want at most %d", len(ctxEncoded), maxEncodedBytes)
		}
	})

	t.Run("read_file empty and past-EOF reads return empty unnumbered structured content while preserving Output and unnumbered tails", func(t *testing.T) {
		edgeDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(edgeDir, "empty.txt"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(edgeDir, "short.txt"), []byte("one\ntwo\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		// >2 MiB file triggers ReadFileRichCtx's unnumbered backward tail scan on negative offset.
		hugeTailBody := strings.Repeat("tail-line-0123456789abcdef\n", 85_000)
		if err := os.WriteFile(filepath.Join(edgeDir, "huge_tail.txt"), []byte(hugeTailBody), 0o600); err != nil {
			t.Fatal(err)
		}
		edgeEnv := execenv.NewLocalExecutionEnvironment(edgeDir)
		t.Cleanup(edgeEnv.Cleanup)

		// 1. Empty file (unwindowed, windowed, and tail).
		for _, tc := range []struct {
			name   string
			args   string
			offset *int
			limit  *int
		}{
			{name: "empty_default", args: `{"file_path":"empty.txt"}`},
			{name: "empty_windowed", args: `{"file_path":"empty.txt","offset":1,"limit":10}`, offset: new(1), limit: new(10)},
			{name: "empty_tail", args: `{"file_path":"empty.txt","offset":-5}`, offset: new(-5)},
		} {
			wantNotice, _, err := edgeEnv.ReadFileRichCtx(t.Context(), "empty.txt", tc.offset, tc.limit)
			if err != nil {
				t.Fatalf("%s ReadFileRichCtx: %v", tc.name, err)
			}
			if wantNotice == "" {
				t.Fatalf("%s expected non-empty display notice from rich reader", tc.name)
			}
			res := reg.ExecuteCall(t.Context(), edgeEnv, llm.ToolCallData{
				ID:        "rf_" + tc.name,
				Name:      "read_file",
				Arguments: json.RawMessage(tc.args),
			})
			if res.IsError {
				t.Fatalf("%s read_file error: %s", tc.name, res.Output)
			}
			if res.Output != wantNotice {
				t.Fatalf("%s Output = %q, want preserved display notice %q", tc.name, res.Output, wantNotice)
			}
			sv, ok := res.StructuredValue.(map[string]any)
			if !ok {
				t.Fatalf("%s StructuredValue = %T, want map[string]any", tc.name, res.StructuredValue)
			}
			if sv["content"] != "" {
				t.Fatalf("%s StructuredValue[content] = %q, want empty string", tc.name, sv["content"])
			}
			if sv["numbered"] != false {
				t.Fatalf("%s StructuredValue[numbered] = %#v, want false", tc.name, sv["numbered"])
			}
			if _, hasStart := sv["start_line"]; hasStart {
				t.Fatalf("%s unexpected start_line = %#v", tc.name, sv["start_line"])
			}
		}

		// 2. Past EOF (windowed and offset-only).
		for _, tc := range []struct {
			name   string
			args   string
			offset *int
			limit  *int
		}{
			{name: "past_eof_offset", args: `{"file_path":"short.txt","offset":99}`, offset: new(99)},
			{name: "past_eof_window", args: `{"file_path":"short.txt","offset":99,"limit":10}`, offset: new(99), limit: new(10)},
		} {
			wantNotice, _, err := edgeEnv.ReadFileRichCtx(t.Context(), "short.txt", tc.offset, tc.limit)
			if err != nil {
				t.Fatalf("%s ReadFileRichCtx: %v", tc.name, err)
			}
			if wantNotice == "" {
				t.Fatalf("%s expected non-empty past-EOF notice from rich reader", tc.name)
			}
			res := reg.ExecuteCall(t.Context(), edgeEnv, llm.ToolCallData{
				ID:        "rf_" + tc.name,
				Name:      "read_file",
				Arguments: json.RawMessage(tc.args),
			})
			if res.IsError {
				t.Fatalf("%s read_file error: %s", tc.name, res.Output)
			}
			if res.Output != wantNotice {
				t.Fatalf("%s Output = %q, want preserved notice %q", tc.name, res.Output, wantNotice)
			}
			if !res.ReadPastEOF {
				t.Fatalf("%s ReadPastEOF = false, want true", tc.name)
			}
			sv := res.StructuredValue.(map[string]any)
			if sv["content"] != "" {
				t.Fatalf("%s StructuredValue[content] = %q, want empty string", tc.name, sv["content"])
			}
			if sv["numbered"] != false {
				t.Fatalf("%s StructuredValue[numbered] = %#v, want false", tc.name, sv["numbered"])
			}
			if sv["offset"] != 99 {
				t.Fatalf("%s StructuredValue[offset] = %#v, want 99", tc.name, sv["offset"])
			}
		}

		// 3. Unnumbered huge-file tail retains file content and reports numbered=false.
		tailOff := -5
		wantTail, wantMeta, err := edgeEnv.ReadFileRichCtx(t.Context(), "huge_tail.txt", &tailOff, nil)
		if err != nil {
			t.Fatalf("huge_tail ReadFileRichCtx: %v", err)
		}
		if !wantMeta.TailMode || wantMeta.StartLine != 0 || wantMeta.EndLine != 0 {
			t.Fatalf("huge_tail fixture meta = %+v, want unnumbered tail", wantMeta)
		}
		tailRes := reg.ExecuteCall(t.Context(), edgeEnv, llm.ToolCallData{
			ID:        "rf_huge_tail",
			Name:      "read_file",
			Arguments: json.RawMessage(`{"file_path":"huge_tail.txt","offset":-5}`),
		})
		if tailRes.IsError {
			t.Fatalf("huge_tail read_file error: %s", tailRes.Output)
		}
		if tailRes.Output != wantTail {
			t.Fatalf("huge_tail Output mismatch")
		}
		tsv := tailRes.StructuredValue.(map[string]any)
		if tsv["content"] != wantTail || tsv["content"] == "" {
			t.Fatalf("huge_tail StructuredValue[content] mismatch (len=%d, want %d)", len(tsv["content"].(string)), len(wantTail))
		}
		if tsv["numbered"] != false {
			t.Fatalf("huge_tail StructuredValue[numbered] = %#v, want false", tsv["numbered"])
		}
		if !tailRes.ReadUnnumberedTail {
			t.Fatalf("huge_tail ReadUnnumberedTail = false, want true")
		}
	})
}
