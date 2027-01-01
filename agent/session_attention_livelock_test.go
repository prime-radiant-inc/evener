package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// The livelock this file pins was reported against a live session: once its
// provider started returning 401, the session ran turn after turn of
// identical failures (turns 1414-1479 in the report, one per paced-retry
// firing), and the Stop button could not end it. Root cause: a failed
// root-delegate-attention notification turn keeps its transcript-owned IDs
// pending and re-arms scheduleRootAttentionRetryLocked
// (finishRootDelegateAttentionTurn in session_attention.go), which doubles
// up to a maximum delay and then fires forever — and the interrupt path
// parks the queue and the steering rail but nothing reaches the attention
// rail, so every firing starts a fresh notification turn the user already
// asked to stop. Each firing is a full turn on the wire, which is what kept
// stealing the input panel's focus.
//
// The fix contract these tests pin, in order:
//
//  1. A PERMANENT provider failure (401) must not re-arm the paced retry.
//     The IDs stay pending and cached — deferred, not dropped — and ride
//     the next genuine wake: a user message, a fresh delegate event,
//     re-engagement after a Stop. A cancelled or user-aborted turn keeps
//     the retry (roundWasCancelled; the retirement family pins the
//     cancelled case); a Stop's own park is what keeps a stopped session
//     stopped.
//  2. A TRANSIENT failure keeps the paced retry. That retry is the delivery
//     guarantee for attention, and the permanent rule must not eat it.
//  3. A Stop parks the attention rail exactly as it parks the queue and the
//     steering: the paced retry cancels, a fresh arm caches its ID without
//     waking the session, a straggler wake stands down without a model turn,
//     and re-engagement (turn/start) re-arms the deferred IDs.
//  4. The park survives the restart the holds it mirrors survive: restore
//     seeds it from the durable holds, so a restarted daemon cannot re-arm
//     pending attention over a queue its user parked.
//  5. Parked is a projection of the durable holds, read at evaluation time:
//     no in-memory copy of the park can disagree with what the user stopped,
//     and a Stop's deferred attention is not autonomous work — the wire
//     state reads idle while it waits for re-engagement.
//
// The tests drive the real durable arm path (appendDelegateNotificationDurably
// + armDelegateAttention), the real turn path (ProcessInputKind with
// EntryNotification), the real interrupt path (InterruptClientMutation), and
// the real restore path (RestoreSessionFromMetaWithConfig), with only the
// LLM boundary scripted.

// newAttentionLivelockSession builds a session whose "openai" provider fails
// every stream with streamErr, on a fake clock, with a counted notify func.
// It returns the adapter so a test can count model calls. No serve loop is
// started: turns are driven by hand, so nothing runs behind the test's back.
func newAttentionLivelockSession(t *testing.T, streamErr error) (*Session, *agenttest.FakeClock, *atomic.Int64, *streamingAdapter) {
	t.Helper()
	return newAttentionLivelockSessionIn(t, t.TempDir(), streamErr)
}

// newAttentionLivelockSessionIn is newAttentionLivelockSession on a
// caller-owned state directory, for a test that restarts from the same state.
func newAttentionLivelockSessionIn(t *testing.T, dir string, streamErr error) (*Session, *agenttest.FakeClock, *atomic.Int64, *streamingAdapter) {
	t.Helper()
	adapter := &streamingAdapter{name: "openai", streamErr: streamErr}
	c := llm.NewClient()
	c.Register(adapter)
	// MaxRetries 0 keeps the transport's own retry out of the picture: what
	// these tests measure is the attention rail's paced retry, not the
	// provider retry chain beneath it.
	policy := llm.RetryPolicy{MaxRetries: 0}
	clk := agenttest.NewFakeClock()
	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{
		StateDir:       dir,
		LLMRetryPolicy: &policy,
		clock:          clk,
	}))
	var notifies atomic.Int64
	sess.SetNotifyFunc(func() { notifies.Add(1) })
	return sess, clk, &notifies, adapter
}

// armOneRootAttention appends a real durable delegate notification and arms
// it, the way a child delegate's terminal notification does.
func armOneRootAttention(t *testing.T, s *Session, delegateID, attentionID string) {
	t.Helper()
	content := "<delegate-notification delegate_id=\"" + delegateID + "\">terminal_error</delegate-notification>"
	if _, err := s.appendDelegateNotificationDurably(attentionID, content); err != nil {
		t.Fatalf("append attention %s: %v", attentionID, err)
	}
	if err := s.armDelegateAttention(attentionID); err != nil {
		t.Fatalf("arm attention %s: %v", attentionID, err)
	}
}

// stopAttentionSession submits a Stop client mutation to s.
func stopAttentionSession(t *testing.T, s *Session, clientMutationID, failure string) {
	t.Helper()
	if _, err := s.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: clientMutationID,
	}, func() {}); err != nil {
		t.Fatalf("%s: %v", failure, err)
	}
}

// reEngageAttentionSession starts a turn that releases a parked attention rail.
func reEngageAttentionSession(t *testing.T, s *Session, clientMutationID, failure string) {
	t.Helper()
	if _, err := s.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: clientMutationID,
		Input:            []appwire.InputItem{{Type: "text", Text: "the user re-engages"}},
	}); err != nil {
		t.Fatalf("%s: %v", failure, err)
	}
}

// attentionRailState snapshots the wake flag, the paced retry's armed flag,
// and the cached pending ID count under one lock acquisition.
func attentionRailState(s *Session) (wake, retryActive bool, pending int) {
	s.attentionMu.Lock()
	defer s.attentionMu.Unlock()
	return s.rootAttentionWake, s.rootAttentionRetry.Active(), len(s.rootAttentionWakeIDs)
}

// A permanent provider failure must not re-arm the paced retry. A 401 cannot
// be retried into success; every firing runs another doomed turn that
// steals focus and burns quota, and nothing ever gives up. The pending IDs
// stay cached for the next genuine wake.
func TestRootAttentionPermanentFailureDoesNotReArmThePacedRetry(t *testing.T) {
	s, clk, notifies, _ := newAttentionLivelockSession(t, llm.ErrorFromHTTPStatus("openai", 401, "unauthorized", nil, nil))
	serveSession(t, s)

	armOneRootAttention(t, s, "dlg_401", "delegate:dlg_401/delivery/1")
	baseline := notifies.Load()

	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err == nil {
		t.Fatal("the 401 notification turn unexpectedly succeeded")
	}

	// The turn consumed the wake; a permanent failure must leave the paced
	// retry disarmed too.
	wake, retryActive, pending := attentionRailState(s)
	if retryActive {
		t.Fatal("a permanent 401 left the paced retry armed; it can never succeed, and every firing runs another doomed turn")
	}
	if wake {
		t.Fatal("a permanent 401 re-armed the attention wake")
	}
	if pending != 1 {
		t.Fatalf("pending attention ids = %d, want 1 (deferred, not dropped)", pending)
	}

	// Nothing fires later either: advancing far past the retry's ceiling
	// must not produce another wake.
	clk.Advance(3 * backoff.MaxDelay)
	clk.Drain()
	wake, retryActive, pending = attentionRailState(s)
	if retryActive {
		t.Fatal("the paced retry rearmed itself after a permanent failure")
	}
	if wake {
		t.Fatal("a timer fired after a permanent failure and re-armed the attention wake")
	}
	if pending != 1 {
		t.Fatalf("pending attention ids after advancing = %d, want 1", pending)
	}
	if got := notifies.Load(); got != baseline {
		t.Fatalf("notifies after a permanent failure = %d, want the baseline %d (no retry wake may fire)", got, baseline)
	}
}

// A transient provider failure keeps the paced retry: that retry is the
// delivery guarantee for attention — the item stays pending and the rail asks
// for another wake. This pins the blast radius of the permanent-failure rule.
func TestRootAttentionTransientFailureKeepsThePacedRetry(t *testing.T) {
	s, clk, notifies, _ := newAttentionLivelockSession(t, llm.ErrorFromHTTPStatus("openai", 503, "upstream unavailable", nil, nil))
	serveSession(t, s)

	armOneRootAttention(t, s, "dlg_503", "delegate:dlg_503/delivery/1")
	baseline := notifies.Load()

	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err == nil {
		t.Fatal("the 503 notification turn unexpectedly succeeded")
	}

	_, retryActive, pending := attentionRailState(s)
	if !retryActive {
		t.Fatal("a transient 503 did not arm the paced retry; the delivery guarantee for transient failures regressed")
	}
	if pending != 1 {
		t.Fatalf("pending attention ids = %d, want 1", pending)
	}

	// The retry fires and asks for another wake.
	clk.Advance(backoff.InitialDelay)
	clk.Drain()
	wake, retryActive, pending := attentionRailState(s)
	if retryActive {
		t.Fatal("the paced retry is still armed after firing; it double-fires")
	}
	if !wake {
		t.Fatal("the paced retry fired without setting the attention wake")
	}
	if pending != 1 {
		t.Fatalf("pending attention ids after the retry fired = %d, want 1", pending)
	}
	if got := notifies.Load(); got == baseline {
		t.Fatal("the paced retry fired without asking for another wake; the delivery is stranded")
	}
}

// A permanent failure pauses the rail. A fresh delegate event re-arms delivery;
// if that attempt then fails transiently, the paced retry owns the next wake.
// That retry moves the session without the user, so the session must read
// Working during the backoff, then deliver when the provider recovers.
func TestRootAttentionTransientRetryAfterAPauseReadsWorking(t *testing.T) {
	dir := t.TempDir()
	adapter := newFakeErrAdapter("openai", []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 401, "unauthorized", nil, nil)
		},
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 503, "upstream unavailable", nil, nil)
		},
		func(llm.Request) (llm.Response, error) { return agenttest.FinalResponse("delivered"), nil },
	})
	c := llm.NewClient()
	c.Register(adapter)
	policy := llm.RetryPolicy{MaxRetries: 0}
	clk := agenttest.NewFakeClock()
	s := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{
		StateDir:       dir,
		LLMRetryPolicy: &policy,
		clock:          clk,
	}))
	defer s.Close()
	var notifies atomic.Int64
	s.SetNotifyFunc(func() { notifies.Add(1) })

	armOneRootAttention(t, s, "dlg_pause", "delegate:dlg_pause/delivery/1")
	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err == nil {
		t.Fatal("the 401 notification turn unexpectedly succeeded")
	}
	if got := s.WireState(); got != appwire.ThreadStatusSystemError {
		t.Fatalf("WireState after the permanent failure = %q, want %q", got, appwire.ThreadStatusSystemError)
	}

	armOneRootAttention(t, s, "dlg_fresh", "delegate:dlg_fresh/delivery/1")
	if got := s.WireState(); got != string(SessionProcessing) {
		t.Fatalf("WireState after a fresh delegate event = %q, want %q", got, SessionProcessing)
	}
	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err == nil {
		t.Fatal("the 503 notification turn unexpectedly succeeded")
	}
	wake, retryActive, pending := attentionRailState(s)
	if wake || !retryActive || pending != 2 {
		t.Fatalf("after the transient failure: wake=%t retry=%t pending=%d, want the paced retry with both IDs (false, true, 2)", wake, retryActive, pending)
	}
	if got := s.WireState(); got != string(SessionProcessing) {
		t.Fatalf("WireState during transient retry backoff = %q, want %q: the retry will deliver without the user", got, SessionProcessing)
	}

	before := notifies.Load()
	clk.Advance(backoff.InitialDelay)
	clk.Drain()
	if notifies.Load() == before {
		t.Fatal("the paced retry fired without waking the session")
	}
	if _, _, pending := attentionRailState(s); pending != 2 {
		t.Fatalf("pending attention after the retry wake = %d, want 2", pending)
	}
	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("delivery turn after the provider recovered: %v", err)
	}
	if s.hasPendingRootDelegateAttention() {
		t.Fatal("the recovered delivery left root attention pending")
	}
	if got := s.WireState(); got != string(SessionIdle) {
		t.Fatalf("WireState after delivery = %q, want idle", got)
	}
}

// A Stop must reach the attention rail the same way it reaches the queue and
// the steering: park it. The paced retry the Stop interrupts cancels, a
// straggler wake stands down without a model turn, a fresh child
// notification caches its ID without waking the session, and the deferred
// IDs re-arm only when the user re-engages.
func TestStopParksRootDelegateAttentionUntilReEngagement(t *testing.T) {
	s, clk, notifies, adapter := newAttentionLivelockSession(t, llm.ErrorFromHTTPStatus("openai", 503, "upstream unavailable", nil, nil))
	// Not serveSession: this test keeps the session unserved so its turns
	// run unnamed and nothing claims the parked queue behind the test's
	// back; the events channel still needs a consumer, so drain by hand.
	drainSessionEvents(s)

	// A queued message is what makes an idle-but-pending session report
	// processing, so the Stop is accepted (the shape pinned by
	// TestStopIsHonestAboutAQueuedMessage).
	queueOneMutation(t, s, "queue-behind-stop", "please still run me")

	// The livelock's own state: pending attention plus a transient failure
	// that left the paced retry armed.
	armOneRootAttention(t, s, "dlg_park", "delegate:dlg_park/delivery/1")
	baseline := notifies.Load()
	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err == nil {
		t.Fatal("the 503 notification turn unexpectedly succeeded")
	}
	if _, retryActive, _ := attentionRailState(s); !retryActive {
		t.Fatal("this test is not in the state it means to be: the transient failure did not arm the paced retry")
	}

	// Stop.
	stopAttentionSession(t, s, "stop-while-attention-pending", "stop")

	wake, retryActive, pending := attentionRailState(s)
	if retryActive {
		t.Fatal("the accepted Stop left the paced retry armed; it fires after the fence and starts another turn the user stopped")
	}
	if wake {
		t.Fatal("the accepted Stop left the attention wake set")
	}
	if pending != 1 {
		t.Fatalf("pending attention ids after the stop = %d, want 1 (a Stop defers deliveries, it does not drop them)", pending)
	}

	// The cancelled retry's stale firing wakes nothing.
	clk.Advance(backoff.InitialDelay)
	clk.Drain()
	wake, _, _ = attentionRailState(s)
	if wake {
		t.Fatal("the cancelled paced retry fired after the Stop and re-armed the attention wake")
	}
	if got := notifies.Load(); got != baseline {
		t.Fatalf("notifies after the Stop = %d, want the baseline %d (nothing may wake a stopped session)", got, baseline)
	}

	// A straggler wake — one already in the notify slot when the Stop
	// landed — stands down rather than running a model turn.
	_, streamCallsBefore := adapter.Counts()
	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("straggler EntryNotification while parked: %v", err)
	}
	_, streamCallsAfter := adapter.Counts()
	if streamCallsAfter != streamCallsBefore {
		t.Fatalf("a straggler wake while parked ran %d model call(s) the user stopped", streamCallsAfter-streamCallsBefore)
	}
	wake, _, pending = attentionRailState(s)
	if wake {
		t.Fatal("the straggler wake re-armed the attention rail while parked")
	}
	if pending != 1 {
		t.Fatalf("pending attention ids after the straggler = %d, want 1", pending)
	}

	// A fresh child notification caches its ID but may not wake the session.
	armOneRootAttention(t, s, "dlg_park", "delegate:dlg_park/delivery/2")
	wake, _, pending = attentionRailState(s)
	if wake {
		t.Fatal("a fresh delegate notification woke a stopped session")
	}
	if pending != 2 {
		t.Fatalf("pending attention ids after the fresh notification = %d, want 2 (the ID must still be cached)", pending)
	}
	if got := notifies.Load(); got != baseline {
		t.Fatalf("notifies after the fresh notification = %d, want the baseline %d (a stopped session stays asleep)", got, baseline)
	}

	// Re-engagement unparks: turn/start releases the rail the same moment
	// it releases QueueHeld, and the deferred attention re-arms.
	beforeReEngage := notifies.Load()
	reEngageAttentionSession(t, s, "start-after-stop", "turn/start after the stop")
	wake, _, pending = attentionRailState(s)
	if !wake {
		t.Fatal("re-engagement did not re-arm the deferred attention wake; the pending deliveries are stranded")
	}
	if pending != 2 {
		t.Fatalf("pending attention ids after re-engagement = %d, want 2", pending)
	}
	if got := notifies.Load(); got == beforeReEngage {
		t.Fatal("re-engagement re-armed the wake without asking for a notification turn to deliver it")
	}
}

// A user-aborted turn keeps the paced retry for the same reason a cancelled
// one does: the abort is the user stopping the request, not the provider
// refusing it, and the delivery the turn owed is still owed. An AbortError
// with no Canceled cause must not fall into the permanent branch — the
// isAbortError half of roundWasCancelled is what keeps it out.
func TestRootAttentionAbortedTurnKeepsThePacedRetry(t *testing.T) {
	s, clk, _, _ := newAttentionLivelockSession(t, llm.NewAbortError("user aborted the request", nil))
	serveSession(t, s)

	armOneRootAttention(t, s, "dlg_abort", "delegate:dlg_abort/delivery/1")

	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err == nil {
		t.Fatal("the aborted notification turn unexpectedly succeeded")
	}

	_, retryActive, pending := attentionRailState(s)
	if !retryActive {
		t.Fatal("an aborted attention turn did not arm the paced retry; the delivery-liveness chain regressed")
	}
	if pending != 1 {
		t.Fatalf("pending attention ids = %d, want 1", pending)
	}
	clk.Advance(backoff.InitialDelay)
	clk.Drain()
	if _, retryActive, _ = attentionRailState(s); retryActive {
		t.Fatal("the paced retry is still armed after firing")
	}
}

// A Stop retried after the user re-engaged must not re-park the attention
// rail: replay re-runs no accept callback, so the durable QueueHeld a park
// mirrors is already released, and the deferred attention the re-engagement
// just re-armed stays armed.
func TestStopReplayAfterReEngagementDoesNotReparkAttention(t *testing.T) {
	s, _, notifies, _ := newAttentionLivelockSession(t, llm.ErrorFromHTTPStatus("openai", 503, "upstream unavailable", nil, nil))
	// Not serveSession, for the same reason as the park test above.
	drainSessionEvents(s)

	queueOneMutation(t, s, "queue-behind-stop", "please still run me")
	armOneRootAttention(t, s, "dlg_replay", "delegate:dlg_replay/delivery/1")

	stopAttentionSession(t, s, "stop-replayed-late", "stop")

	// Re-engage: turn/start unparks and re-arms the deferred attention.
	reEngageAttentionSession(t, s, "start-after-stop", "turn/start after the stop")
	wake, retryActive, pending := attentionRailState(s)
	if !wake || retryActive || pending != 1 {
		t.Fatalf("re-engagement left wake=%t retry=%t pending=%d; this test is not in the state it means to be", wake, retryActive, pending)
	}
	afterReEngage := notifies.Load()

	// The Stop's client retries it after its response was lost: the store
	// replays the terminal mutation.
	stopAttentionSession(t, s, "stop-replayed-late", "replayed stop")

	wake, retryActive, pending = attentionRailState(s)
	if !wake {
		t.Fatal("the replayed Stop re-parked the attention rail past the user's live engagement; QueueHeld is released, so nothing would re-arm it until the next re-engagement")
	}
	if retryActive {
		t.Fatal("this test is not in the state it means to be: no paced retry should be armed here")
	}
	if pending != 1 {
		t.Fatalf("pending attention ids after the replay = %d, want 1", pending)
	}
	if got := notifies.Load(); got != afterReEngage {
		t.Fatalf("notifies after the replay = %d, want %d (the replayed Stop re-parked and re-armed nothing)", got, afterReEngage)
	}
}

// A steer is the user speaking again, so it releases the root attention rail
// a Stop parked and re-arms its deferred deliveries. The holds are the park's
// only storage, so the fresh accept's clear plus this wake is the whole
// release (lifecycle ruling 2026-11-09, issue #191).
func TestSteerReEngagesParkedRootAttention(t *testing.T) {
	t.Parallel()
	s, _, notifies, _ := newAttentionLivelockSession(t, llm.ErrorFromHTTPStatus("openai", 503, "upstream unavailable", nil, nil))
	drainSessionEvents(s)

	armOneRootAttention(t, s, "dlg_steer", "delegate:dlg_steer/delivery/1")
	stopAttentionSession(t, s, "stop-over-attention", "stop")
	if !s.rootAttentionRailParked() {
		t.Fatal("precondition: the Stop did not park the attention rail")
	}
	before := notifies.Load()

	if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-after-stop",
		Input:            []appwire.InputItem{{Type: "text", Text: "do this instead"}},
	}); err != nil {
		t.Fatalf("steer: %v", err)
	}
	wake, retryActive, pending := attentionRailState(s)
	if !wake || retryActive || pending != 1 {
		t.Fatalf("steer left wake=%t retry=%t pending=%d; the deferred attention must re-arm", wake, retryActive, pending)
	}
	if got := notifies.Load(); got == before {
		t.Fatal("the steer did not notify the deferred attention wake")
	}
}

// A replayed accept must not unpark the rail: replay re-runs no effect
// callback, so it releases no QueueHeld, and a Stop that landed after the
// original application must keep the session silent. A client retrying a
// turn/queue whose response was lost wakes nothing.
func TestReplayedAcceptAfterStopDoesNotWakeTheSession(t *testing.T) {
	s, _, _, _ := newAttentionLivelockSession(t, llm.ErrorFromHTTPStatus("openai", 503, "upstream unavailable", nil, nil))
	drainSessionEvents(s)

	queueOneMutation(t, s, "queue-behind-stop", "please still run me")
	armOneRootAttention(t, s, "dlg_replay_accept", "delegate:dlg_replay_accept/delivery/1")

	stopAttentionSession(t, s, "stop-before-replayed-accept", "first stop")

	// Fresh re-engagement: the queue accept unparks and re-arms.
	queueOneMutation(t, s, "q-retry-me", "the user re-engages")
	wake, _, pending := attentionRailState(s)
	if !wake || pending != 1 {
		t.Fatalf("re-engagement left wake=%t pending=%d; this test is not in the state it means to be", wake, pending)
	}

	// A second Stop parks again, now over the re-armed wake.
	stopAttentionSession(t, s, "stop-after-re-engagement", "second stop")
	wake, _, _ = attentionRailState(s)
	if wake {
		t.Fatal("the second stop did not park the re-armed rail; this test is not in the state it means to be")
	}
	// The queue accept's client retries it after its response was lost: the
	// store replays the terminal mutation, and the replayed accept must not
	// unpark.
	queueOneMutation(t, s, "q-retry-me", "the user re-engages")

	wake, _, pending = attentionRailState(s)
	if wake {
		t.Fatal("a replayed accept unparked the attention rail past the Stop that landed after its original application")
	}
	if pending != 1 {
		t.Fatalf("pending attention ids after the replayed accept = %d, want 1", pending)
	}
	// The replayed accept may still re-provoke the pending-input wake — a
	// replayed queue accept owes the queue its run (wms7), and the parked
	// claim path declines the nudge. That wake is the queue's business; the
	// attention rail's state is this test's contract, asserted above and
	// below.

	// And the rail still suppresses a fresh arm.
	armOneRootAttention(t, s, "dlg_replay_accept", "delegate:dlg_replay_accept/delivery/2")
	wake, _, pending = attentionRailState(s)
	if wake {
		t.Fatal("a fresh delegate notification woke a session the replay left unparked")
	}
	if pending != 2 {
		t.Fatalf("pending attention ids after the fresh arm = %d, want 2", pending)
	}
}

// A replayed Stop parks while either durable hold its fresh application
// mirrored still stands. Today's re-engagements release QueueHeld and
// SteeringHeld together, so a steering hold outliving its queue hold takes
// the same hand-seeded shape the steering-hold tests use — the guard reads
// both precisely so a future asymmetric release cannot leave a stopped rail
// live.
func TestReplayedStopParksWhileASteeringHoldStands(t *testing.T) {
	s, _, notifies, _ := newAttentionLivelockSession(t, llm.ErrorFromHTTPStatus("openai", 503, "upstream unavailable", nil, nil))
	drainSessionEvents(s)

	queueOneMutation(t, s, "queue-behind-stop", "please still run me")
	armOneRootAttention(t, s, "dlg_steer_hold", "delegate:dlg_steer_hold/delivery/1")

	stopAttentionSession(t, s, "stop-with-a-steer-hold", "stop")

	// Fresh re-engagement releases both holds and unparks.
	reEngageAttentionSession(t, s, "start-after-stop", "turn/start after the stop")
	wake, _, _ := attentionRailState(s)
	if !wake {
		t.Fatal("re-engagement did not re-arm; this test is not in the state it means to be")
	}

	// The asymmetric hold: steering standing, queue released.
	if err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.QueueHeld = false
		snapshot.SteeringHeld = true
		return nil
	}); err != nil {
		t.Fatalf("seed the steering-only hold: %v", err)
	}
	beforeReplay := notifies.Load()

	// The Stop's client retries it: the replay must park against the standing
	// steering hold.
	stopAttentionSession(t, s, "stop-with-a-steer-hold", "replayed stop")

	wake, _, pending := attentionRailState(s)
	if wake {
		t.Fatal("the replayed Stop left the attention rail live beside a standing steering hold it should have parked against")
	}
	if pending != 1 {
		t.Fatalf("pending attention ids after the replayed stop = %d, want 1", pending)
	}
	if got := notifies.Load(); got != beforeReplay {
		t.Fatalf("notifies after the replayed stop = %d, want %d (the park asks for no wake)", got, beforeReplay)
	}
}

// A stale watch tick — one whose token died or whose timer was cleared after
// it queued — counts toward the outer gate's raw peek but delivers nothing:
// filterDeliverableJobNotifications drops it. Alone on a parked rail it must
// not phantom-open the gate and run a model turn the user stopped; the
// in-turn stand-down catches what the raw-depth carve-out let through.
func TestStaleWatchTickDoesNotPhantomOpenTheParkedGate(t *testing.T) {
	s, _, _, adapter := newAttentionLivelockSession(t, llm.ErrorFromHTTPStatus("openai", 503, "upstream unavailable", nil, nil))
	drainSessionEvents(s)

	queueOneMutation(t, s, "queue-behind-stop", "please still run me")
	armOneRootAttention(t, s, "dlg_stale_tick", "delegate:dlg_stale_tick/delivery/1")

	stopAttentionSession(t, s, "stop-before-stale-tick", "stop")

	// A watch tick whose timer does not exist: queued raw, dropped by the
	// deliverability filter.
	s.enqueueJobNotification(delivery.JobNotification{
		Kind:    delivery.JobNotificationKindWatch,
		Status:  delivery.JobNotificationEventWatch,
		WatchID: "ghost-timer",
	})

	_, streamCallsBefore := adapter.Counts()
	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("stale-tick wake while parked: %v", err)
	}
	_, streamCallsAfter := adapter.Counts()
	if streamCallsAfter != streamCallsBefore {
		t.Fatalf("a stale watch tick phantom-opened the parked gate and ran %d model call(s) the user stopped", streamCallsAfter-streamCallsBefore)
	}
	wake, _, pending := attentionRailState(s)
	if wake {
		t.Fatal("the stale-tick wake re-armed the attention rail while parked")
	}
	if pending != 1 {
		t.Fatalf("pending attention ids after the stale tick = %d, want 1", pending)
	}
}

// A wake that carries a REAL job notification still runs while parked — job
// delivery is not the user's to stop — and the parked attention it carries in
// history rides that successful turn: a notification turn resolves its begin
// snapshot, so the attention is delivered, not stranded. The rail itself
// stays parked; only re-engagement unparks.
func TestParkedRailRunsAJobCarryingWakeAndDeliversItsAttention(t *testing.T) {
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", repeatFinalResponse(4, "ok")...))
	clk := agenttest.NewFakeClock()
	s := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{
		StateDir:       dir,
		clock:          clk,
		LLMRetryPolicy: &llm.RetryPolicy{MaxRetries: 0},
	}))
	var notifies atomic.Int64
	s.SetNotifyFunc(func() { notifies.Add(1) })
	drainSessionEvents(s)

	queueOneMutation(t, s, "queue-behind-stop", "please still run me")
	armOneRootAttention(t, s, "dlg_job", "delegate:dlg_job/delivery/1")

	stopAttentionSession(t, s, "stop-before-job", "stop")

	// A watch frame with no timer identity is deliverable by construction:
	// the deliverability filter only demands timer liveness for named ticks.
	beforeEnqueue := notifies.Load()
	s.enqueueJobNotificationAndNotify(delivery.JobNotification{
		Kind:   delivery.JobNotificationKindWatch,
		Status: delivery.JobNotificationEventWatch,
		JobID:  "live-watch",
	})
	if got := notifies.Load(); got != beforeEnqueue+1 {
		t.Fatalf("the job notification's enqueue asked for %d wake(s), want exactly one", got-beforeEnqueue)
	}

	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("job-carrying wake while parked: %v", err)
	}

	// The turn ran and succeeded, which the consumption proves: a successful
	// notification turn resolves its begin snapshot.
	fold, err := attentionfold.Read(transcriptPath(dir, s.ID()), s.ID())
	if err != nil {
		t.Fatalf("read fold: %v", err)
	}
	if pending := fold.PendingIDs(); len(pending) != 0 {
		t.Fatalf("the job turn left its begin-snapshot attention unresolved: %v", pending)
	}
	wake, retryActive, pending := attentionRailState(s)
	if wake || retryActive || pending != 0 {
		t.Fatalf("after the job turn: wake=%t retry=%t pending=%d, want the attention delivered", wake, retryActive, pending)
	}

	// The rail stays parked: a fresh arm is still cached silently.
	armOneRootAttention(t, s, "dlg_job", "delegate:dlg_job/delivery/2")
	wake, _, pending = attentionRailState(s)
	if wake || pending != 1 {
		t.Fatalf("after the fresh arm on the still-parked rail: wake=%t pending=%d, want cached and silent", wake, pending)
	}
}

// A Stop's parked attention is not live work for a drain: it is deferred to
// re-engagement and must not hold the drain open or keep its rung spinning.
func TestParkedRootAttentionIsNotDrainLive(t *testing.T) {
	s, _, _, _ := newAttentionLivelockSession(t, llm.ErrorFromHTTPStatus("openai", 503, "upstream unavailable", nil, nil))
	drainSessionEvents(s)

	queueOneMutation(t, s, "queue-behind-stop", "please still run me")
	armOneRootAttention(t, s, "dlg_drain_live", "delegate:dlg_drain_live/delivery/1")

	live, err := s.subtreeHasLiveComponent()
	if err != nil {
		t.Fatalf("subtreeHasLiveComponent: %v", err)
	}
	if !live {
		t.Fatal("this test is not in the state it means to be: pending attention should read live before the Stop")
	}

	stopAttentionSession(t, s, "stop-before-drain", "stop")

	live, err = s.subtreeHasLiveComponent()
	if err != nil {
		t.Fatalf("subtreeHasLiveComponent after the stop: %v", err)
	}
	if live {
		t.Fatal("parked attention keeps the drain's liveness read busy; it is deferred to re-engagement and must not hold a drain open")
	}
}

// A Stop's park must survive the restart the holds it mirrors survive.
// Restore rebuilds the wake cache from the transcript fold; when a durable
// hold stands there, the rebuilt rail must come up parked rather than waking
// over a queue the user parked. The old restore armed the wake unconditionally,
// so one transient failure re-armed the paced retry and reproduced the exact
// livelock this series ends — one restart later. The crash-during-Stop
// recovery finalizes the fence but leaves the holds standing, so seeding
// from them covers that path too.
func TestRestartSeedsTheAttentionParkFromTheDurableHolds(t *testing.T) {
	dir := t.TempDir()
	transient := llm.ErrorFromHTTPStatus("openai", 503, "upstream unavailable", nil, nil)

	// Session one: pending durable attention plus an accepted Stop.
	s, clk, _, _ := newAttentionLivelockSessionIn(t, dir, transient)
	policy := llm.RetryPolicy{MaxRetries: 0}
	drainSessionEvents(s)
	id := s.Meta().ID

	queueOneMutation(t, s, "queue-behind-stop", "please still run me")
	armOneRootAttention(t, s, "dlg_restart", "delegate:dlg_restart/delivery/1")
	stopAttentionSession(t, s, "stop-before-restart", "stop")
	if !s.rootAttentionRailParked() {
		t.Fatal("this test is not in the state it means to be: the accepted Stop left the live rail unparked")
	}
	// The crash: no re-engagement, the process just ends. The holds and the
	// transcript survive it; the in-memory park and wake do not.
	s.Close()

	// Session two: the restart, through the same restore plumbing a daemon
	// restart uses, with the livelock's own transient provider behind it.
	meta, err := schema.LoadSessionMeta(dir, id)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	restoredClient := llm.NewClient()
	adapter := &streamingAdapter{name: "openai", streamErr: transient}
	restoredClient.Register(adapter)
	restored, err := RestoreSessionFromMetaWithConfig(restoredClient, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{
		StateDir:       dir,
		LLMRetryPolicy: &policy,
		clock:          clk,
	})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	t.Cleanup(func() { restored.Close() })
	var restoredNotifies atomic.Int64
	restored.SetNotifyFunc(func() { restoredNotifies.Add(1) })
	drainSessionEvents(restored)

	if !restored.rootAttentionRailParked() {
		t.Fatal("the restart lost the Stop's park: restore rebuilt the rail unparked, and the pending attention can re-arm the paced retry over a queue the user parked")
	}
	wake, retryActive, pending := attentionRailState(restored)
	if wake {
		t.Fatal("restore woke the attention rail over a still-held queue")
	}
	if retryActive {
		t.Fatal("restore armed the paced retry")
	}
	if pending != 1 {
		t.Fatalf("pending attention ids after restore = %d, want 1 (deferred, not dropped)", pending)
	}

	// A wake that reaches the parked rail stands down without a model turn,
	// exactly as it does live.
	_, streamCallsBefore := adapter.Counts()
	if _, err := restored.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("straggler EntryNotification while parked after restore: %v", err)
	}
	_, streamCallsAfter := adapter.Counts()
	if streamCallsAfter != streamCallsBefore {
		t.Fatalf("a straggler wake while parked after restore ran %d model call(s) the user stopped", streamCallsAfter-streamCallsBefore)
	}
	if wake, _, _ := attentionRailState(restored); wake {
		t.Fatal("the straggler wake re-armed the attention rail while parked after restore")
	}

	// Re-engagement unparks and re-arms the deferred attention, so the
	// restart deferred the delivery rather than dropping it.
	beforeReEngage := restoredNotifies.Load()
	reEngageAttentionSession(t, restored, "start-after-restart", "turn/start after the restart")
	wake, _, pending = attentionRailState(restored)
	if !wake {
		t.Fatal("re-engagement did not re-arm the deferred attention wake after the restart; the pending deliveries are stranded")
	}
	if pending != 1 {
		t.Fatalf("pending attention ids after re-engagement = %d, want 1", pending)
	}
	if got := restoredNotifies.Load(); got == beforeReEngage {
		t.Fatal("re-engagement re-armed the wake without asking for a notification turn to deliver it")
	}
}

// The rail's parked state is not stored beside the wake cache: it is a
// projection of the durable holds, read at evaluation time. Pin the
// projection directly — a hold set through the store alone parks the rail,
// and clearing it through the store alone releases it, with no park or
// unpark call in between. An in-memory flag would stay stale at exactly the
// moments a Stop and a re-engagement race, and the stale copy is what could
// re-open the livelock over a queue the user parked.
func TestAttentionRailParkedIsAProjectionOfTheDurableHolds(t *testing.T) {
	s, _, _, _ := newAttentionLivelockSession(t, llm.ErrorFromHTTPStatus("openai", 503, "upstream unavailable", nil, nil))
	drainSessionEvents(s)

	if s.rootAttentionRailParked() {
		t.Fatal("a session with no holds must read unparked")
	}
	// The hold arrives through the store only — the way a Stop's admission
	// writes it — with no park call.
	if err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.QueueHeld = true
		return nil
	}); err != nil {
		t.Fatalf("seed the hold: %v", err)
	}
	if !s.rootAttentionRailParked() {
		t.Fatal("a standing durable hold must park the rail with no in-memory park write; a stored flag could disagree with the holds")
	}
	if err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.QueueHeld = false
		return nil
	}); err != nil {
		t.Fatalf("clear the hold: %v", err)
	}
	if s.rootAttentionRailParked() {
		t.Fatal("a released hold must release the rail with no in-memory unpark write")
	}
}

// A Stop-parked rail's deferred attention is not autonomous work: nothing
// idle after the Stop — exactly as a parked queue reads zero for
// pendingQueueDepth — and the busy projection returns with re-engagement.
func TestParkedRootAttentionIsNotAutonomousWork(t *testing.T) {
	s, _, _, _ := newAttentionLivelockSession(t, llm.ErrorFromHTTPStatus("openai", 503, "upstream unavailable", nil, nil))
	drainSessionEvents(s)

	queueOneMutation(t, s, "queue-behind-stop", "please still run me")
	armOneRootAttention(t, s, "dlg_busy", "delegate:dlg_busy/delivery/1")

	if got := s.WireState(); got != string(SessionProcessing) {
		t.Fatalf("this test is not in the state it means to be: pending attention plus a queued message must read busy before the Stop, got %q", got)
	}
	stopAttentionSession(t, s, "stop-before-busy-read", "stop")
	if got := s.WireState(); got != string(SessionIdle) {
		t.Fatalf("a Stop-parked session projects %q; parked attention is deferred to re-engagement and must not read as autonomous work", got)
	}

	// Re-engagement restores the busy projection: the still-pending
	// attention counts as work again once the rail is released.
	reEngageAttentionSession(t, s, "start-after-stop", "turn/start after the stop")
	if got := s.WireState(); got != string(SessionProcessing) {
		t.Fatalf("re-engagement must restore the busy projection, got %q", got)
	}
}

// pausedWarnings serves s, collecting the attention-paused warnings it emits.
// The returned func closes s and waits for its event drain to finish, so the
// warnings it returns are every one the session emitted.
func pausedWarnings(t *testing.T, s *Session) func() []events.WarningData {
	t.Helper()
	var warnings []events.WarningData
	drained := make(chan struct{})
	s.ConsumeEventsLossless(func(ev events.SessionEvent) {
		if warning, ok := ev.Data.(events.WarningData); ok && warning.Code == events.WarningCodeAttentionPaused {
			warnings = append(warnings, warning)
		}
	}, func() { close(drained) })
	return func() []events.WarningData {
		s.Close()
		<-drained
		return warnings
	}
}

// When a permanent provider failure defers the root's pending delegate
// attention (#2329: the paced retry stands down so a dead credential isn't
// hit every 5s), nothing said so: the updates just stopped arriving. The
// session now warns once per deferral, visible at every level, naming the
// provider and how to resume. A second failure in the same episode says
// nothing new.
func TestPermanentFailureDeferringAttentionWarnsOnceWithHowToResume(t *testing.T) {
	s, _, _, _ := newAttentionLivelockSession(t, llm.ErrorFromHTTPStatus("openai", 401, "unauthorized", nil, nil))
	warnings := pausedWarnings(t, s)

	armOneRootAttention(t, s, "dlg_401", "delegate:dlg_401/delivery/1")
	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err == nil {
		t.Fatal("the 401 notification turn unexpectedly succeeded")
	}
	armOneRootAttention(t, s, "dlg_401b", "delegate:dlg_401b/delivery/1")
	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err == nil {
		t.Fatal("the second 401 notification turn unexpectedly succeeded")
	}

	got := warnings()
	if len(got) != 1 {
		t.Fatalf("paused warnings = %+v, want exactly one for the episode", got)
	}
	if !strings.Contains(got[0].Message, "Sign in to openai, then send a message to continue") {
		t.Fatalf("paused warning = %q, want it to say how to resume", got[0].Message)
	}
}

// The episode ends when a root attention turn delivers: a later permanent
// failure is a new pause, worth saying again.
func TestAttentionPauseWarnsAgainAfterADelivery(t *testing.T) {
	s, _, _, _ := newAttentionLivelockSession(t, llm.ErrorFromHTTPStatus("openai", 401, "unauthorized", nil, nil))
	warnings := pausedWarnings(t, s)

	armOneRootAttention(t, s, "dlg_a", "delegate:dlg_a/delivery/1")
	_, _ = s.ProcessInputKind(context.Background(), "", nil, EntryNotification)
	// The deferred attention rides a later turn that succeeds (a user's
	// message, say) and resolves.
	if err := s.finishRootDelegateAttentionTurn([]string{"delegate:dlg_a/delivery/1"}, nil); err != nil {
		t.Fatalf("resolve the deferred attention: %v", err)
	}
	armOneRootAttention(t, s, "dlg_b", "delegate:dlg_b/delivery/1")
	_, _ = s.ProcessInputKind(context.Background(), "", nil, EntryNotification)

	if got := warnings(); len(got) != 2 {
		t.Fatalf("paused warnings = %d, want one per deferral episode (2)", len(got))
	}
}

// A model switch is a change that can make the deferred attention
// deliverable, so it re-arms the wake the permanent failure stood down.
func TestModelSwitchResumesAttentionAPermanentFailureDeferred(t *testing.T) {
	s, _, notifies, _ := newAttentionLivelockSession(t, llm.ErrorFromHTTPStatus("openai", 401, "unauthorized", nil, nil))
	serveSession(t, s)

	armOneRootAttention(t, s, "dlg_sw", "delegate:dlg_sw/delivery/1")
	_, _ = s.ProcessInputKind(context.Background(), "", nil, EntryNotification)
	if wake, _, pending := attentionRailState(s); wake || pending != 1 {
		t.Fatalf("after the 401: wake=%t pending=%d, want deferred (false, 1)", wake, pending)
	}
	baseline := notifies.Load()

	if err := s.SetModel("", "gpt-5.4"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	if wake, _, pending := attentionRailState(s); !wake || pending != 1 {
		t.Fatalf("after a model switch: wake=%t pending=%d, want the deferred attention re-armed (true, 1)", wake, pending)
	}
	if notifies.Load() == baseline {
		t.Fatal("a model switch re-armed the wake without notifying the serve loop")
	}
}

// The pause says what would resume delivery, by the failure's kind.
func TestAttentionPausedMessageSaysHowToResume(t *testing.T) {
	t.Parallel()
	cases := []struct {
		err  error
		want string
	}{
		{llm.ErrorFromHTTPStatus("work", 401, "unauthorized", nil, nil), "work rejected the credential. Sign in to work, then send a message to continue."},
		{llm.ErrorFromHTTPStatus("work", 403, "forbidden", nil, nil), "work refused access. Check your access to work, then send a message to continue."},
		{llm.ErrorFromHTTPStatus("work", 404, "no such model", nil, nil), "work refused the request. Switch models or send a message to continue."},
	}
	for _, tc := range cases {
		if got := rootAttentionPausedMessage(tc.err); !strings.HasSuffix(got, tc.want) {
			t.Errorf("paused message for %v = %q, want it to end %q", tc.err, got, tc.want)
		}
	}
}

// The pause warning names the provider instance (Evener's own configuration)
// and nothing a provider said: its hint is the failure's kind and status. A
// provider's error body can carry anything, so none of it reaches the
// transcript or this line in the daemon log. Not parallel: it swaps the
// default slog handler.
func TestAttentionPausedWarningCarriesNoProviderText(t *testing.T) {
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	const canary = "PROVIDER-BODY-CANARY sk-live-secret"
	s, _, _, _ := newAttentionLivelockSession(t, llm.ErrorFromHTTPStatus("openai", 401, canary, map[string]any{"error": map[string]any{"message": canary}}, nil))
	warnings := pausedWarnings(t, s)

	armOneRootAttention(t, s, "dlg_canary", "delegate:dlg_canary/delivery/1")
	_, _ = s.ProcessInputKind(context.Background(), "", nil, EntryNotification)

	got := warnings()
	if len(got) != 1 {
		t.Fatalf("paused warnings = %+v, want one", got)
	}
	encoded, err := json.Marshal(got[0])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "CANARY") || strings.Contains(string(encoded), "sk-live") {
		t.Fatalf("paused warning carries provider text: %s", encoded)
	}
	if got[0].Hint != "HTTP 401 (authentication)" {
		t.Fatalf("paused warning hint = %q, want the kind and status only", got[0].Hint)
	}
	if strings.Contains(logged.String(), "CANARY") || !strings.Contains(logged.String(), "background updates paused") {
		t.Fatalf("daemon log = %q, want the pause logged without provider text", logged.String())
	}
}

// A spent quota says when it resets, in UTC, since the daemon may run in
// another zone than the person reading.
func TestAttentionPausedMessageNamesTheQuotaResetInUTC(t *testing.T) {
	t.Parallel()
	body := map[string]any{"error": map[string]any{"type": "usage_limit_reached", "message": "The usage limit has been reached", "resets_at": json.Number("1785258150")}}
	err := llm.ErrorFromHTTPStatus("work", 429, "responses.create(stream) failed", body, nil)
	if llm.Kind(err) != llm.KindQuotaExceeded {
		t.Fatalf("fixture kind = %v, want quota exceeded", llm.Kind(err))
	}
	want := "work's usage limit is reached until " + time.Unix(1785258150, 0).UTC().Format("Jan 2 15:04 UTC") + "."
	if got := rootAttentionPausedMessage(err); !strings.Contains(got, want) {
		t.Fatalf("quota message = %q, want it to contain %q", got, want)
	}
}

// Paused root attention must read Failed, not Working, until a fresh wake.
func TestPausedRootAttentionIsNotAutonomousWork(t *testing.T) {
	s, _, _, _ := newAttentionLivelockSession(t, llm.ErrorFromHTTPStatus("openai", 429, "responses.create(stream) failed",
		map[string]any{"error": map[string]any{"code": "insufficient_quota", "message": "You exceeded your current quota"}}, nil))
	evs, mu, done := collectEvents(s)

	armOneRootAttention(t, s, "dlg_quota", "delegate:dlg_quota/delivery/1")
	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err == nil {
		t.Fatal("the exhausted-quota notification turn unexpectedly succeeded")
	}
	if wake, retryActive, pending := attentionRailState(s); wake || retryActive || pending != 1 {
		t.Fatalf("after the permanent failure: wake=%t retry=%t pending=%d, want deferred attention (false, false, 1)", wake, retryActive, pending)
	}
	if got := s.restingWireState(); got != appwire.ThreadStatusSystemError {
		t.Fatalf("RestingWireState after the paused attention turn = %q, want %q", got, appwire.ThreadStatusSystemError)
	}
	if got := s.WireState(); got != appwire.ThreadStatusSystemError {
		t.Fatalf("WireState after the paused attention turn = %q, want %q: paused attention cannot move the session without the user", got, appwire.ThreadStatusSystemError)
	}

	// A fresh delegate event is a new genuine wake, not the paused retry: it
	// re-arms delivery and the session reads busy again until that attempt
	// settles.
	armOneRootAttention(t, s, "dlg_fresh", "delegate:dlg_fresh/delivery/1")
	if wake, _, pending := attentionRailState(s); !wake || pending != 2 {
		t.Fatalf("after a fresh delegate event: wake=%t pending=%d, want the wake re-armed with both IDs (true, 2)", wake, pending)
	}
	if got := s.WireState(); got != string(SessionProcessing) {
		t.Fatalf("WireState after a fresh delegate event = %q, want %q: the fresh wake can deliver without the user", got, SessionProcessing)
	}

	s.Close()
	waitForTestSignal(t, done, "event collector drain")
	mu.Lock()
	defer mu.Unlock()
	var failedEnd *events.SessionEndData
	for _, ev := range *evs {
		if d, ok := ev.Data.(events.SessionEndData); ok && ev.Kind == events.EventSessionEnd && d.Reason == "turn_failed" {
			failedEnd = &d
		}
	}
	if failedEnd == nil {
		t.Fatal("the paused attention turn emitted no turn_failed SESSION_END")
	}
	if failedEnd.State != appwire.ThreadStatusSystemError {
		t.Fatalf("turn_failed SESSION_END State = %q, want %q: the client must see the failure, not Working", failedEnd.State, appwire.ThreadStatusSystemError)
	}
}

// A model switch re-arms attention only when a permanent failure deferred
// it. Attention waiting out a transient failure keeps its backoff: a switch
// must not skip it.
func TestModelSwitchLeavesATransientBackoffAlone(t *testing.T) {
	s, _, _, _ := newAttentionLivelockSession(t, llm.ErrorFromHTTPStatus("openai", 503, "unavailable", nil, nil))
	serveSession(t, s)

	armOneRootAttention(t, s, "dlg_503", "delegate:dlg_503/delivery/1")
	_, _ = s.ProcessInputKind(context.Background(), "", nil, EntryNotification)
	if wake, retryActive, _ := attentionRailState(s); wake || !retryActive {
		t.Fatalf("after a 503: wake=%t retry=%t, want the paced retry armed", wake, retryActive)
	}
	if err := s.SetModel("", "gpt-5.4"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	if wake, retryActive, _ := attentionRailState(s); wake || !retryActive {
		t.Fatalf("after a model switch: wake=%t retry=%t, want the backoff left alone", wake, retryActive)
	}
}

// A Stop's park wins over a model switch: the deferred attention waits for
// the user's re-engagement, not for a switch.
func TestModelSwitchDoesNotReopenAStopParkedRail(t *testing.T) {
	s, _, _, _ := newAttentionLivelockSession(t, llm.ErrorFromHTTPStatus("openai", 401, "unauthorized", nil, nil))
	// Unserved, as TestStopParksRootDelegateAttentionUntilReEngagement keeps
	// it, so nothing claims the parked queue behind the test's back.
	drainSessionEvents(s)
	queueOneMutation(t, s, "queue-behind-stop", "please still run me")
	armOneRootAttention(t, s, "dlg_stop", "delegate:dlg_stop/delivery/1")
	_, _ = s.ProcessInputKind(context.Background(), "", nil, EntryNotification)
	stopAttentionSession(t, s, "stop-before-model-switch", "stop")
	if !s.rootAttentionRailParked() {
		t.Fatal("this test is not in the state it means to be: the Stop did not park the rail")
	}
	if err := s.SetModel("", "gpt-5.4"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	if wake, _, pending := attentionRailState(s); wake || pending != 1 {
		t.Fatalf("after a model switch on a Stop-parked rail: wake=%t pending=%d, want it still parked (false, 1)", wake, pending)
	}
}

// TestHasPendingRootDelegateAttentionNilGuard covers the nil-session guard.
func TestHasPendingRootDelegateAttentionNilGuard(t *testing.T) {
	t.Parallel()
	var s *Session
	if s.hasPendingRootDelegateAttention() {
		t.Fatal("nil session should return false")
	}
}

// TestIsRootDelegateAttentionReceiverNilGuard covers the nil-session and
// nil-controller guards.
func TestIsRootDelegateAttentionReceiverNilGuard(t *testing.T) {
	t.Parallel()
	var s *Session
	if s.isRootDelegateAttentionReceiver() {
		t.Fatal("nil session should return false")
	}
	// Session without delegate controller returns false — create a bare
	// session that never initialized a delegate controller.
	s2 := &Session{}
	if s2.isRootDelegateAttentionReceiver() {
		t.Fatal("session without controller should return false")
	}
}

// TestHasPendingDelegateAttentionArmRetryNilGuard covers the nil-session guard.
func TestHasPendingDelegateAttentionArmRetryNilGuard(t *testing.T) {
	t.Parallel()
	var s *Session
	if s.hasPendingDelegateAttentionArmRetry() {
		t.Fatal("nil session should return false")
	}
}

// TestPendingDelegateAttentionIDsNilGuard covers the nil-session guard.
func TestPendingDelegateAttentionIDsNilGuard(t *testing.T) {
	t.Parallel()
	var s *Session
	ids, err := s.pendingDelegateAttentionIDs()
	if err != nil || ids != nil {
		t.Fatalf("nil session: ids=%v err=%v", ids, err)
	}
}

// TestFinishRootDelegateAttentionTurnEmptyIDs covers the empty-ids early-return.
func TestFinishRootDelegateAttentionTurnEmptyIDs(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	if err := s.finishRootDelegateAttentionTurn(nil, nil); err != nil {
		t.Fatalf("empty ids: %v", err)
	}
	if err := s.finishRootDelegateAttentionTurn([]string{}, nil); err != nil {
		t.Fatalf("empty slice: %v", err)
	}
}
