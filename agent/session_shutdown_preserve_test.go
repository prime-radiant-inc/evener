package agent

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// signalBlockingAdapter blocks a model call until the turn's context is
// cancelled, letting a test deliver cancellation at a known mid-turn point.
type signalBlockingAdapter struct {
	entered chan struct{}
	once    sync.Once
}

func newSignalBlockingAdapter() *signalBlockingAdapter {
	return &signalBlockingAdapter{entered: make(chan struct{})}
}

func (a *signalBlockingAdapter) Name() string { return "openai" }

func (a *signalBlockingAdapter) Complete(ctx context.Context, _ llm.Request) (llm.Response, error) {
	a.once.Do(func() { close(a.entered) })
	<-ctx.Done()
	return llm.Response{}, ctx.Err()
}

func (a *signalBlockingAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

type signalPreserveFixture struct {
	dir         string
	session     *Session
	adapter     *signalBlockingAdapter
	cancelSig   context.CancelFunc
	runCtx      context.Context
	started     appwire.TurnStartResponse
	mutationID  string
	processDone chan struct{}
	processErr  chan error
}

func newSignalPreserveFixture(t *testing.T) *signalPreserveFixture {
	t.Helper()
	dir := t.TempDir()
	signalCtx, cancelSig := context.WithCancel(context.Background())
	runCtx, cancelRun := context.WithCancel(signalCtx)
	runCtx = WithSignalShutdown(runCtx, signalCtx)
	cfg := minimalTestSessionConfig(t)
	cfg.LifetimeContext = runCtx
	cfg.AgentsDocPath = filepath.Join(t.TempDir(), "missing-AGENTS.md")
	adapter := newSignalBlockingAdapter()
	session := newSession(t, withConfig(cfg), withStateDir(dir), withDir(dir), withAdapter(adapter))
	f := &signalPreserveFixture{
		dir:         dir,
		session:     session,
		adapter:     adapter,
		cancelSig:   cancelSig,
		runCtx:      runCtx,
		mutationID:  "signal-turn",
		processDone: make(chan struct{}),
		processErr:  make(chan error, 1),
	}
	t.Cleanup(func() {
		cancelSig()
		cancelRun()
	})
	started, err := session.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: f.mutationID,
		Input:            []appwire.InputItem{{Type: "text", Text: "continue after restart"}},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	f.started = started
	return f
}

func (f *signalPreserveFixture) startTurn(turnCtx context.Context, t *testing.T) {
	t.Helper()
	go func() {
		defer close(f.processDone)
		_, ran, err := f.session.ProcessClientMutationStart(turnCtx, nil)
		if err == nil && !ran {
			err = errors.New("turn did not run")
		}
		f.processErr <- err
	}()
	// TRIPWIRE: model request reaches provider well under 1s; hang guard
	testwait.Receive(t, "the model request to reach the provider", f.adapter.entered)
}

// TestSignalShutdownPreservesInterruptedClientTurnForRestore pins the
// supervisor-signal death class: the cancelled turn's durable client-mutation
// execution stays pending, leaves its transcript execution open, and is
// reclaimed by the replacement daemon from the ordinary restore path. The
// reclaimed turn completes normally and no longer blocks idle retirement.
func TestSignalShutdownPreservesInterruptedClientTurnForRestore(t *testing.T) {
	t.Parallel()
	f := newSignalPreserveFixture(t)
	f.startTurn(f.runCtx, t)
	f.cancelSig()
	// TRIPWIRE: cancellation round-trip well under 1s; hang guard
	err := testwait.Receive(t, "the cancelled turn to return", f.processErr)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled turn error = %v, want context.Canceled", err)
	}

	snapshot := f.session.clientMutations.Snapshot()
	pending, ok := snapshot.PendingExecutions[f.mutationID]
	if !ok {
		t.Fatalf("signal-cancelled turn was finalized instead of preserved: %+v", snapshot)
	}
	if pending.TurnID != f.started.Turn.ID || pending.Method != mutationstore.MethodStart || pending.ExecutionState != "incorporated" {
		t.Fatalf("preserved pending = %+v, want the in-flight turn %q incorporated", pending, f.started.Turn.ID)
	}
	if snapshot.ActiveTurnID != f.started.Turn.ID {
		t.Fatalf("ActiveTurnID = %q, want the preserved turn %q", snapshot.ActiveTurnID, f.started.Turn.ID)
	}
	record := snapshot.Journal[f.mutationID]
	if record.OperationState == mutationstore.OperationTerminal {
		t.Fatalf("journal record was finalized: %+v", record)
	}

	f.session.CloseForShutdown()
	_, entries, _, err := transcriptview.ReadTranscript(context.Background(), schema.SessionTranscriptPath(f.dir, f.session.ID()), f.dir)
	if err != nil {
		t.Fatalf("read transcript after shutdown: %v", err)
	}
	if !transcript.ExecutionTurns(slices.All(entries))[f.started.Turn.ID] {
		t.Fatal("preserved turn's transcript execution was closed at shutdown")
	}
	for _, entry := range entries {
		turn := entry.Turn
		if turn.TurnID == f.started.Turn.ID && turn.Kind == schema.TurnCompletion {
			t.Fatalf("preserved turn recorded a completion at shutdown: %+v", turn)
		}
		if turn.Kind == schema.TurnSteering && turn.OwningTurnID == f.started.Turn.ID {
			t.Fatalf("preserved turn recorded an interrupt steering marker at shutdown: %+v", turn)
		}
	}

	meta, err := schema.LoadSessionMeta(f.dir, f.session.ID())
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", func(llm.Request) llm.Response {
		return agenttest.FinalResponse("reclaimed")
	}))
	registerTestSessionNamer(client)
	profile := withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2"))
	restored, err := RestoreSessionFromMetaWithConfig(client, profile, execenv.NewLocalExecutionEnvironment(f.dir), meta, RestoreSessionConfig{
		StateDir: f.dir,
		testOnly: sharingHostProbe(testConfig{skipGitSnapshot: true}),
	})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	t.Cleanup(restored.Close)
	if restored.recoveredTurnID != f.started.Turn.ID {
		t.Fatalf("recoveredTurnID = %q, want %q", restored.recoveredTurnID, f.started.Turn.ID)
	}
	if runnableID, runnable := restored.runnableClientMutationStartTurnID(); !runnable || runnableID != f.started.Turn.ID {
		t.Fatalf("runnable preserved turn = %q/%v, want %q runnable", runnableID, runnable, f.started.Turn.ID)
	}
	_, ran, err := restored.ProcessClientMutationStart(context.Background(), nil)
	if err != nil || !ran {
		t.Fatalf("reclaim ran %v err %v, want preserved turn %q to run", ran, err, f.started.Turn.ID)
	}
	settled := restored.clientMutations.Snapshot()
	if len(settled.PendingExecutions) != 0 || settled.ActiveTurnID != "" {
		t.Fatalf("reclaimed turn did not settle: %+v", settled)
	}
	record = settled.Journal[f.mutationID]
	if record.OperationState != mutationstore.OperationTerminal {
		t.Fatalf("reclaimed journal record = %+v, want terminal", record)
	}
	_, entries, _, err = transcriptview.ReadTranscript(context.Background(), schema.SessionTranscriptPath(f.dir, restored.ID()), f.dir)
	if err != nil {
		t.Fatalf("read transcript after reclaim: %v", err)
	}
	if transcript.ExecutionTurns(slices.All(entries))[f.started.Turn.ID] {
		t.Fatalf("reclaimed turn %q is still open after completion", f.started.Turn.ID)
	}
	if restored.clientMutations.RetirementInputPending() {
		t.Fatal("completed reclaimed turn still blocks idle retirement")
	}
	controller, err := NewRetirementController(0, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	if err := controller.AttachRoot(restored); err != nil {
		t.Fatalf("AttachRoot: %v", err)
	}
	claim, state, err := controller.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("idle retirement after reclaimed turn = claim %v err %v snapshot %+v", claim, err, state)
	}
	_ = controller.Abort(claim, "prepare_failed")
}

// TestExplicitStopStillFinalizesUnderSignalMarkedContext pins the other side of
// the split: an explicit Stop's own cancellation settles the turn and its
// interrupt fence even though the daemon carries the signal-shutdown marker.
func TestExplicitStopStillFinalizesUnderSignalMarkedContext(t *testing.T) {
	t.Parallel()
	f := newSignalPreserveFixture(t)
	turnCtx, cancelTurn := context.WithCancel(f.runCtx)
	defer cancelTurn()
	f.startTurn(turnCtx, t)
	var cancelOnce sync.Once
	_, stopErr := f.session.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "explicit-stop",
	}, func() {
		cancelOnce.Do(func() {
			cancelTurn()
			<-f.processDone
		})
	})
	if stopErr != nil {
		t.Fatalf("InterruptClientMutation: %v", stopErr)
	}
	// TRIPWIRE: explicit Stop round-trip well under 1s; hang guard
	err := testwait.Receive(t, "the stopped turn to return", f.processErr)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("stopped turn returned %v, want context.Canceled", err)
	}
	snapshot := f.session.clientMutations.Snapshot()
	if len(snapshot.PendingExecutions) != 0 || snapshot.ActiveTurnID != "" || snapshot.InterruptFence != nil {
		t.Fatalf("explicit Stop left durable work unsettled: %+v", snapshot)
	}
	record := snapshot.Journal[f.mutationID]
	if record.OperationState != mutationstore.OperationTerminal || record.ExecutionState != "interrupted" {
		t.Fatalf("explicit Stop record = %+v, want terminal interrupted", record)
	}
}
