package agent

import (
	"context"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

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
	snapshot := s.clientMutations.snapshot()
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
	snapshot := s.clientMutations.snapshot()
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
			before := s.clientMutations.snapshot().AcceptedTurns
			if err := run(s); err != nil {
				t.Fatalf("run: %v", err)
			}
			if got := s.clientMutations.snapshot().AcceptedTurns; got != before+1 {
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
