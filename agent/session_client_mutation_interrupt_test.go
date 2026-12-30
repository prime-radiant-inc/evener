package agent

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/appwire"
)

func TestClientMutation_InterruptWaitReleasesSerializerAndRunnerTerminalizesFence(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()
	params := appwire.TurnStartParams{
		ClientMutationID: "start-for-interrupt",
		Input:            []appwire.InputItem{{Type: "text", Text: "interrupt this"}},
	}
	started, err := sess.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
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
		t.Fatalf("incorporate start: %v", err)
	}
	interrupt := appwire.TurnInterruptParams{
		ClientMutationID: "interrupt-barrier",
	}
	cancelSignaled := make(chan struct{})
	serializerReleased := make(chan bool, 1)
	releaseWait := make(chan struct{})
	responseCh := make(chan appwire.TurnInterruptResponse, 1)
	errCh := make(chan error, 1)
	go func() {
		response, err := sess.InterruptClientMutation(context.Background(), interrupt, func() {
			serializerReleased <- sess.clientMutations.SerializerFreeForTest()
			close(cancelSignaled)
			<-releaseWait
		})
		responseCh <- response
		errCh <- err
	}()
	<-cancelSignaled

	if !<-serializerReleased {
		t.Fatal("interrupt cancellation/wait callback ran while serializer was held")
	}
	retryResponseCh := make(chan appwire.TurnInterruptResponse, 1)
	retryErrCh := make(chan error, 1)
	unexpectedRetryCancel := make(chan struct{}, 1)
	retryJoined := make(chan struct{})
	sess.clientMutationInterruptJoined = func() { close(retryJoined) }
	go func() {
		response, err := sess.InterruptClientMutation(context.Background(), interrupt, func() {
			unexpectedRetryCancel <- struct{}{}
		})
		retryResponseCh <- response
		retryErrCh <- err
	}()
	<-retryJoined
	queuedDuringFence := appwire.TurnQueueParams{
		ClientMutationID: "queue-during-interrupt-fence",
		Input:            []appwire.InputItem{{Type: "text", Text: "must not pass fence"}},
	}
	if _, err := sess.AcceptClientMutationQueue(queuedDuringFence); err == nil {
		t.Fatal("queue mutation passed an active interrupt fence")
	}
	if err := sess.completeClientMutationInterruptedTurn(params.ClientMutationID); err != nil {
		t.Fatalf("runner terminal transition: %v", err)
	}
	terminalWhileWaiting := sess.clientMutations.Snapshot()
	if terminalWhileWaiting.InterruptFence != nil ||
		terminalWhileWaiting.ActiveTurnID != "" ||
		terminalWhileWaiting.Journal[params.ClientMutationID].ExecutionState != "interrupted" ||
		terminalWhileWaiting.Journal[interrupt.ClientMutationID].OperationState != mutationstore.OperationTerminal {
		t.Fatalf("runner did not atomically terminalize interrupt while RPC waited: %#v", terminalWhileWaiting)
	}
	close(releaseWait)
	if err := <-errCh; err != nil {
		t.Fatalf("InterruptClientMutation: %v", err)
	}
	response := <-responseCh
	if response.Receipt.Disposition != appwire.MutationDispositionApplied ||
		response.Receipt.TurnID != started.Turn.ID {
		t.Fatalf("interrupt response = %#v", response)
	}
	if err := <-retryErrCh; err != nil {
		t.Fatalf("same-ID joined retry: %v", err)
	}
	retryResponse := <-retryResponseCh
	if retryResponse.Receipt.Disposition != appwire.MutationDispositionReplayed ||
		retryResponse.Receipt.TurnID != started.Turn.ID {
		t.Fatalf("same-ID joined retry = %#v", retryResponse)
	}
	select {
	case <-unexpectedRetryCancel:
		t.Fatal("same-ID joined retry signaled cancellation again")
	default:
	}
	snapshot := sess.clientMutations.Snapshot()
	if snapshot.InterruptFence != nil || snapshot.ActiveTurnID != "" {
		t.Fatalf("terminal interrupt state: fence=%#v active=%q", snapshot.InterruptFence, snapshot.ActiveTurnID)
	}
	if snapshot.Journal[params.ClientMutationID].ExecutionState != "interrupted" {
		t.Fatalf("target record = %#v", snapshot.Journal[params.ClientMutationID])
	}
	interruptRecord := snapshot.Journal[interrupt.ClientMutationID]
	if interruptRecord.OperationState != mutationstore.OperationTerminal ||
		interruptRecord.ExecutionState != "interrupted" {
		t.Fatalf("interrupt record = %#v", interruptRecord)
	}
	if len(snapshot.InputQueue) != 0 {
		t.Fatalf("incompatible queue mutation crossed interrupt fence: %#v", snapshot.InputQueue)
	}
	if sess.clientMutations.InterruptCallbackCompleted(interrupt.ClientMutationID) {
		t.Fatal("runner-terminalized interrupt retained its callback completion marker")
	}
	replayed, err := sess.InterruptClientMutation(context.Background(), interrupt, func() {
		t.Fatal("replayed interrupt signaled cancellation again")
	})
	if err != nil {
		t.Fatalf("replay interrupt: %v", err)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed ||
		replayed.Receipt.TurnID != started.Turn.ID {
		t.Fatalf("replayed interrupt = %#v", replayed)
	}
}

func TestClientMutation_InterruptCrashAfterFenceRecoversTerminalReceipt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	id := sess.ID()
	start := appwire.TurnStartParams{
		ClientMutationID: "start-before-interrupt-crash",
		Input:            []appwire.InputItem{{Type: "text", Text: "interrupt across restart"}},
	}
	started, err := sess.AcceptClientMutationStart(start)
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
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
		t.Fatalf("incorporate start: %v", err)
	}
	injected := errors.New("crash after interrupt fence")
	sess.clientMutations.Faults.AfterReservation = func() error { return injected }
	interrupt := appwire.TurnInterruptParams{
		ClientMutationID: "interrupt-crash-after-fence",
	}
	canceled := false
	if _, err := sess.InterruptClientMutation(context.Background(), interrupt, func() {
		canceled = true
	}); !errors.Is(err, injected) {
		t.Fatalf("InterruptClientMutation error = %v, want %v", err, injected)
	}
	if canceled {
		t.Fatal("interrupt signaled cancellation after simulated handler crash")
	}
	fenced := sess.clientMutations.Snapshot()
	if fenced.InterruptFence == nil ||
		fenced.InterruptFence.ClientMutationID != interrupt.ClientMutationID ||
		fenced.Journal[interrupt.ClientMutationID].OperationState != mutationstore.OperationInFlight {
		t.Fatalf("durable crash fence = %#v", fenced)
	}
	sess.Close()

	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()
	recovered := restored.clientMutations.Snapshot()
	if recovered.InterruptFence != nil || recovered.ActiveTurnID != "" {
		t.Fatalf("recovered interrupt fence=%#v active=%q", recovered.InterruptFence, recovered.ActiveTurnID)
	}
	if recovered.Journal[start.ClientMutationID].ExecutionState != "interrupted" {
		t.Fatalf("recovered target = %#v", recovered.Journal[start.ClientMutationID])
	}
	interruptRecord := recovered.Journal[interrupt.ClientMutationID]
	if interruptRecord.OperationState != mutationstore.OperationTerminal ||
		interruptRecord.ExecutionState != "interrupted" {
		t.Fatalf("recovered interrupt = %#v", interruptRecord)
	}
	replayed, err := restored.InterruptClientMutation(context.Background(), interrupt, func() {
		t.Fatal("recovered interrupt replay signaled cancellation")
	})
	if err != nil {
		t.Fatalf("replay recovered interrupt: %v", err)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed ||
		replayed.Receipt.TurnID != started.Turn.ID {
		t.Fatalf("recovered interrupt replay = %#v", replayed)
	}
}

func TestClientMutation_InterruptReservationFaultSameProcessRetryTakesOverAndCancels(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()
	start := appwire.TurnStartParams{
		ClientMutationID: "start-before-interrupt-takeover",
		Input:            []appwire.InputItem{{Type: "text", Text: "cancel on takeover"}},
	}
	started, err := sess.AcceptClientMutationStart(start)
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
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
		t.Fatalf("incorporate start: %v", err)
	}
	injected := errors.New("reservation owner lost")
	faulted := false
	sess.clientMutations.Faults.AfterReservation = func() error {
		if !faulted {
			faulted = true
			return injected
		}
		return nil
	}
	interrupt := appwire.TurnInterruptParams{
		ClientMutationID: "interrupt-same-process-takeover",
	}
	cancelCalls := 0
	if _, err := sess.InterruptClientMutation(context.Background(), interrupt, func() {
		cancelCalls++
	}); !errors.Is(err, injected) {
		t.Fatalf("first interrupt error = %v, want %v", err, injected)
	}
	if cancelCalls != 0 {
		t.Fatalf("failed reservation owner canceled %d times, want 0", cancelCalls)
	}

	response, err := sess.InterruptClientMutation(context.Background(), interrupt, func() {
		cancelCalls++
		if err := sess.completeClientMutationInterruptedTurn(start.ClientMutationID); err != nil {
			t.Errorf("runner terminal transition: %v", err)
		}
	})
	if err != nil {
		t.Fatalf("same-process interrupt takeover: %v", err)
	}
	if cancelCalls != 1 {
		t.Fatalf("same-process takeover cancellation calls = %d, want 1", cancelCalls)
	}
	if response.Receipt.Disposition != appwire.MutationDispositionApplied ||
		response.Receipt.TurnID != started.Turn.ID {
		t.Fatalf("same-process takeover response = %#v", response)
	}
	record := sess.clientMutations.Snapshot().Journal[interrupt.ClientMutationID]
	if record.AttemptGeneration != 2 ||
		record.OperationState != mutationstore.OperationTerminal {
		t.Fatalf("same-process takeover record = %#v", record)
	}
}

func TestClientMutation_InterruptAcceptedStartFallbackTerminalizesTargetAtomically(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()
	start := appwire.TurnStartParams{
		ClientMutationID: "start-accepted-before-interrupt",
		Input:            []appwire.InputItem{{Type: "text", Text: "never run this accepted start"}},
	}
	started, err := sess.AcceptClientMutationStart(start)
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	interrupt := appwire.TurnInterruptParams{
		ClientMutationID: "interrupt-accepted-start",
	}
	cancelCalls := 0
	response, err := sess.InterruptClientMutation(context.Background(), interrupt, func() {
		cancelCalls++
	})
	if err != nil {
		t.Fatalf("InterruptClientMutation: %v", err)
	}
	if cancelCalls != 1 {
		t.Fatalf("accepted-start cancellation calls = %d, want 1", cancelCalls)
	}
	if response.Receipt.TurnID != started.Turn.ID {
		t.Fatalf("interrupt receipt turn = %q, want %q", response.Receipt.TurnID, started.Turn.ID)
	}

	snapshot := sess.clientMutations.Snapshot()
	target := snapshot.Journal[start.ClientMutationID]
	receipt := snapshot.Journal[interrupt.ClientMutationID]
	if target.OperationState != mutationstore.OperationTerminal ||
		target.ExecutionState != "interrupted" ||
		len(target.Payload) != 0 {
		t.Fatalf("accepted interrupt target = %#v, want compact interrupted terminal", target)
	}
	if receipt.OperationState != mutationstore.OperationTerminal ||
		receipt.ExecutionState != "interrupted" {
		t.Fatalf("accepted interrupt receipt = %#v", receipt)
	}
	if _, pending := snapshot.PendingExecutions[start.ClientMutationID]; pending {
		t.Fatal("successfully interrupted accepted start remained pending")
	}
	if _, reserved := snapshot.BudgetReservations[start.ClientMutationID]; reserved {
		t.Fatal("successfully interrupted accepted start retained its turn budget")
	}
	if snapshot.ActiveTurnID != "" || snapshot.InterruptFence != nil {
		t.Fatalf("accepted interrupt terminal state: active=%q fence=%#v",
			snapshot.ActiveTurnID, snapshot.InterruptFence)
	}
	if sess.clientMutations.InterruptCallbackCompleted(interrupt.ClientMutationID) {
		t.Fatal("accepted interrupt retained its callback completion marker")
	}
	if claimed, ok, err := sess.claimClientMutationStart(); err != nil || ok {
		t.Fatalf("interrupted accepted start remained claimable: claimed=%#v ok=%v err=%v", claimed, ok, err)
	}
}

func TestClientMutation_InterruptPostSignalEffectFailureDirectRetryDoesNotCancelTwice(t *testing.T) {
	t.Parallel()
	sess, start, started := newIncorporatedInterruptTestStart(t, "direct")
	defer sess.Close()
	interrupt := appwire.TurnInterruptParams{
		ClientMutationID: "interrupt-post-signal-direct",
	}
	injected := errors.New("interrupt terminal effect write failed")
	faulted := false
	sess.clientMutations.Faults.BeforeEffectSnapshotRename = func() error {
		if !faulted {
			faulted = true
			return injected
		}
		return nil
	}
	cancelCalls := 0
	if _, err := sess.InterruptClientMutation(context.Background(), interrupt, func() {
		cancelCalls++
	}); !errors.Is(err, injected) {
		t.Fatalf("first interrupt error = %v, want %v", err, injected)
	}
	if cancelCalls != 1 {
		t.Fatalf("first interrupt cancellation calls = %d, want 1", cancelCalls)
	}
	fenced := sess.clientMutations.Snapshot()
	if fenced.InterruptFence == nil ||
		fenced.Journal[interrupt.ClientMutationID].OperationState != mutationstore.OperationInFlight ||
		fenced.PendingExecutions[start.ClientMutationID].ExecutionState != "incorporated" {
		t.Fatalf("post-signal failed effect state = %#v", fenced)
	}
	if !sess.clientMutations.InterruptCallbackCompleted(interrupt.ClientMutationID) {
		t.Fatal("post-signal failed effect lost its callback completion marker")
	}

	response, err := sess.InterruptClientMutation(context.Background(), interrupt, func() {
		cancelCalls++
	})
	if err != nil {
		t.Fatalf("direct post-signal takeover: %v", err)
	}
	if cancelCalls != 1 {
		t.Fatalf("direct post-signal takeover cancellation calls = %d, want 1", cancelCalls)
	}
	if response.Receipt.TurnID != started.Turn.ID {
		t.Fatalf("direct takeover receipt = %#v", response)
	}
	assertAtomicInterruptedMutation(t, sess, start.ClientMutationID, interrupt.ClientMutationID)
}

func TestClientMutation_InterruptPostSignalEffectFailureJoinedRetryDoesNotCancelTwice(t *testing.T) {
	t.Parallel()
	sess, start, started := newIncorporatedInterruptTestStart(t, "joined")
	defer sess.Close()
	interrupt := appwire.TurnInterruptParams{
		ClientMutationID: "interrupt-post-signal-joined",
	}
	injected := errors.New("joined interrupt terminal effect write failed")
	faulted := false
	sess.clientMutations.Faults.BeforeEffectSnapshotRename = func() error {
		if !faulted {
			faulted = true
			return injected
		}
		return nil
	}
	var cancelCalls atomic.Int32
	cancelReturned := make(chan struct{})
	releaseOwnerWait := make(chan struct{})
	ownerErr := make(chan error, 1)
	ownerReturned := make(chan struct{})
	retryJoined := make(chan struct{})
	// The owner's failed update releases its lease, so the joined retry can
	// take over and finalize the interrupt before the owner reads the journal
	// back. An owner that finds its interrupt durably terminal reports it
	// applied, so the owner's own write error is only observable when the
	// retry takes over after the owner has returned. Hold the retry until then.
	sess.clientMutationInterruptJoined = func() {
		close(retryJoined)
		<-ownerReturned
	}
	go func() {
		_, err := sess.InterruptClientMutation(context.Background(), interrupt, func() {
			cancelCalls.Add(1)
			close(cancelReturned)
			<-releaseOwnerWait
		})
		ownerErr <- err
		close(ownerReturned)
	}()
	<-cancelReturned

	retryResponse := make(chan appwire.TurnInterruptResponse, 1)
	retryErr := make(chan error, 1)
	go func() {
		response, err := sess.InterruptClientMutation(context.Background(), interrupt, func() {
			cancelCalls.Add(1)
		})
		retryResponse <- response
		retryErr <- err
	}()
	<-retryJoined
	close(releaseOwnerWait)
	if err := <-ownerErr; !errors.Is(err, injected) {
		t.Fatalf("owner interrupt error = %v, want %v", err, injected)
	}
	if err := <-retryErr; err != nil {
		t.Fatalf("joined post-signal takeover: %v", err)
	}
	response := <-retryResponse
	if response.Receipt.TurnID != started.Turn.ID {
		t.Fatalf("joined takeover receipt = %#v", response)
	}
	if got := cancelCalls.Load(); got != 1 {
		t.Fatalf("joined post-signal takeover cancellation calls = %d, want 1", got)
	}
	assertAtomicInterruptedMutation(t, sess, start.ClientMutationID, interrupt.ClientMutationID)
}

func newIncorporatedInterruptTestStart(
	t *testing.T,
	suffix string,
) (*Session, appwire.TurnStartParams, appwire.TurnStartResponse) {
	t.Helper()
	sess := newQueuePersistTestSession(t, t.TempDir())
	start := appwire.TurnStartParams{
		ClientMutationID: "start-before-post-signal-" + suffix,
		Input:            []appwire.InputItem{{Type: "text", Text: "interrupt after signal " + suffix}},
	}
	started, err := sess.AcceptClientMutationStart(start)
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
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
		t.Fatalf("incorporate start: %v", err)
	}
	return sess, start, started
}

func assertAtomicInterruptedMutation(t *testing.T, sess *Session, targetID, interruptID string) {
	t.Helper()
	snapshot := sess.clientMutations.Snapshot()
	target := snapshot.Journal[targetID]
	receipt := snapshot.Journal[interruptID]
	if target.OperationState != mutationstore.OperationTerminal ||
		target.ExecutionState != "interrupted" ||
		receipt.OperationState != mutationstore.OperationTerminal ||
		receipt.ExecutionState != "interrupted" ||
		snapshot.InterruptFence != nil ||
		snapshot.ActiveTurnID != "" {
		t.Fatalf("atomic interrupted snapshot: target=%#v receipt=%#v fence=%#v active=%q",
			target, receipt, snapshot.InterruptFence, snapshot.ActiveTurnID)
	}
	if _, pending := snapshot.PendingExecutions[targetID]; pending {
		t.Fatal("atomically interrupted target remained pending")
	}
	if sess.clientMutations.InterruptCallbackCompleted(interruptID) {
		t.Fatal("terminal interrupt retained its callback completion marker")
	}
}

// TestWithQueuedInputDrainOnInterrupt covers WithQueuedInputDrainOnInterrupt
// and WithQueuedInputDrainOnInterruptHandler.
func TestWithQueuedInputDrainOnInterrupt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	rootCtx := context.Background()
	// Basic drain context.
	drained := WithQueuedInputDrainOnInterrupt(ctx, rootCtx)
	cfg, ok := drained.Value(queuedInputDrainContextKey{}).(queuedInputDrainConfig)
	if !ok {
		t.Fatal("drain config not found in context")
	}
	if cfg.rootCtx == nil {
		t.Fatal("rootCtx should not be nil")
	}
	// With nil rootCtx -> defaults to context.Background().
	drained = WithQueuedInputDrainOnInterrupt(ctx, nil)
	cfg, ok = drained.Value(queuedInputDrainContextKey{}).(queuedInputDrainConfig)
	if !ok {
		t.Fatal("drain config not found")
	}
	if cfg.rootCtx == nil {
		t.Fatal("nil rootCtx should default to Background")
	}
	// With a custom nextCtx handler.
	called := false
	nextCtx := func(ctx context.Context) (context.Context, context.CancelFunc) {
		called = true
		return ctx, func() {}
	}
	drained = WithQueuedInputDrainOnInterruptHandler(ctx, rootCtx, nextCtx)
	cfg, _ = drained.Value(queuedInputDrainContextKey{}).(queuedInputDrainConfig)
	if cfg.nextCtx == nil {
		t.Fatal("nextCtx handler should be stored")
	}
	// Call the handler to verify it's the one we passed.
	_, cancel := cfg.nextCtx(ctx)
	defer cancel()
	if !called {
		t.Fatal("nextCtx handler should have been called")
	}
}

// The default queued-input drain configuration is accepted for a cancelled turn
// and builds a usable next-turn context.
func TestQueuedInputDrainOnInterruptDefaultsToADrainContext(t *testing.T) {
	t.Parallel()
	ctx := WithQueuedInputDrainOnInterrupt(context.Background(), nil)
	cfg, ok := interruptDrainConfig(ctx, context.Canceled)
	if !ok {
		t.Fatal("default queued-input drain config was rejected")
	}
	if got := cfg.nextTurnContext(); got == nil {
		t.Fatal("default queued-input drain context was nil")
	}
}
