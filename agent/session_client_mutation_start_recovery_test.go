package agent

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/internal/attentionfold"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func TestClientMutation_StartAcceptedRecordRestoresAsRunnableStart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	id := sess.ID()
	params := appwire.TurnStartParams{
		ClientMutationID: "start-accepted-recovery",
		Input: []appwire.InputItem{
			{Type: "text", Text: "resume this exact start"},
			{Type: "image", MediaType: "image/png", Data: []byte("start-image"), Name: "start.png"},
		},
	}
	request := testClientMutationRequest(t, "turn/start", params.ClientMutationID, params)
	if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.NextTurnSequence = 1
		snapshot.Journal[params.ClientMutationID] = mutationstore.Record{
			ClientMutationID:  params.ClientMutationID,
			Method:            "turn/start",
			Payload:           append(json.RawMessage(nil), request.Payload...),
			StableTurnID:      "turn_1",
			PayloadHash:       request.PayloadHash,
			OperationState:    mutationstore.OperationApplied,
			ExecutionState:    "accepted",
			ProjectionState:   appwire.MutationProjectionReflected,
			AttemptGeneration: 1,
		}
		snapshot.BudgetReservations[params.ClientMutationID] = mutationstore.BudgetReservation{
			TurnID: "turn_1",
			Slots:  1,
		}
		snapshot.PendingExecutions[params.ClientMutationID] = appwire.PendingMutation{
			ClientMutationID: params.ClientMutationID,
			Method:           "turn/start",
			Input:            mutationstore.CloneInput(params.Input),
			ExecutionState:   "accepted",
			TurnID:           "turn_1",
			ProjectionState:  appwire.MutationProjectionReflected,
		}
		return nil
	}); err != nil {
		t.Fatalf("seed accepted start: %v", err)
	}
	sess.Close()

	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()

	wakes := 0
	restored.SetClientMutationStartWakeFunc(func() { wakes++ })
	if wakes != 1 {
		t.Fatalf("restored accepted start wake count = %d, want 1", wakes)
	}
	if got := restored.WireState(); got != string(SessionProcessing) {
		t.Fatalf("restored accepted start wire state = %q, want runnable %q", got, SessionProcessing)
	}
	if got := restored.SteeringQueueSnapshot(); len(got) != 0 {
		t.Fatalf("restored accepted start was projected as steering: %#v", got)
	}
	pending := restored.clientMutations.Snapshot().PendingExecutions[params.ClientMutationID]
	if pending.ExecutionState != "accepted" ||
		pending.TurnID != "turn_1" ||
		!reflect.DeepEqual(pending.Input, params.Input) {
		t.Fatalf("restored accepted start = %#v, want complete runnable input with stable identity", pending)
	}
	claimed, ok, err := restored.claimClientMutationStart()
	if err != nil {
		t.Fatalf("claimClientMutationStart after restore: %v", err)
	}
	if !ok ||
		claimed.ClientMutationID != params.ClientMutationID ||
		claimed.StableTurnID != "turn_1" ||
		claimed.Text != "resume this exact start" ||
		len(claimed.Images) != 1 {
		t.Fatalf("restored claimed start = %#v, ok=%v", claimed, ok)
	}
}

func TestClientMutation_StartAcceptanceOwnsRunnableInputBeforeWake(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	params := appwire.TurnStartParams{
		ClientMutationID: "start-before-wake",
		Input: []appwire.InputItem{
			{Type: "text", Text: "run after durable acceptance"},
			{Type: "image", MediaType: "image/png", Data: []byte("start-image"), Name: "start.png"},
		},
	}
	var atWake mutationstore.Snapshot
	wakes := 0
	sess.SetClientMutationStartWakeFunc(func() {
		wakes++
		atWake = sess.clientMutations.Snapshot()
	})

	response, err := sess.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	if wakes != 1 {
		t.Fatalf("wake count = %d, want 1", wakes)
	}
	record := atWake.Journal[params.ClientMutationID]
	pending := atWake.PendingExecutions[params.ClientMutationID]
	if record.OperationState != mutationstore.OperationApplied ||
		record.ExecutionState != "accepted" ||
		record.StableTurnID == "" ||
		pending.ExecutionState != "accepted" ||
		pending.TurnID != record.StableTurnID ||
		!reflect.DeepEqual(pending.Input, params.Input) {
		t.Fatalf("state visible to wake = record %#v pending %#v", record, pending)
	}
	reservation, reserved := atWake.BudgetReservations[params.ClientMutationID]
	if !reserved || reservation.TurnID != record.StableTurnID || reservation.Slots != 1 {
		t.Fatalf("budget reservation visible to wake = %#v, present=%v", reservation, reserved)
	}
	if atWake.ActiveTurnID != record.StableTurnID ||
		response.Turn.ID != record.StableTurnID ||
		response.Receipt.TurnID != record.StableTurnID {
		t.Fatalf("stable turn identities: active=%q turn=%q receipt=%q record=%q",
			atWake.ActiveTurnID, response.Turn.ID, response.Receipt.TurnID, record.StableTurnID)
	}

	replayed, err := sess.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatalf("replay accepted start: %v", err)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed ||
		replayed.Turn.ID != response.Turn.ID {
		t.Fatalf("replayed start = %#v, want same turn with replayed receipt", replayed)
	}
	if wakes != 2 {
		t.Fatalf("wake count after replayed still-runnable start = %d, want 2", wakes)
	}

	claimed, ok, err := sess.claimClientMutationStart()
	if err != nil {
		t.Fatalf("claimClientMutationStart: %v", err)
	}
	if !ok ||
		claimed.ClientMutationID != params.ClientMutationID ||
		claimed.StableTurnID != record.StableTurnID ||
		claimed.Text != "run after durable acceptance" ||
		len(claimed.Images) != 1 {
		t.Fatalf("claimed start = %#v, ok=%v", claimed, ok)
	}
	claimedSnapshot := sess.clientMutations.Snapshot()
	if got := claimedSnapshot.PendingExecutions[params.ClientMutationID].ExecutionState; got != "claimed" {
		t.Fatalf("claimed execution state = %q, want claimed", got)
	}
	if _, reserved := claimedSnapshot.BudgetReservations[params.ClientMutationID]; reserved {
		t.Fatal("claimed start retained its budget reservation")
	}
	if claimedSnapshot.AcceptedTurns != 1 {
		t.Fatalf("accepted turns after claim = %d, want 1", claimedSnapshot.AcceptedTurns)
	}
}

func TestClientMutation_ProcessStartUsesDurablePayloadAndIdentity(t *testing.T) {
	t.Parallel()
	sess := newSession(t,
		withSteps(func(llm.Request) llm.Response { return agenttest.FinalResponse("done") }),
		withConfig(SessionConfig{
			MaxSubagentDepth: 1,
			testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
		}),
	)
	params := appwire.TurnStartParams{
		ClientMutationID: "process-durable-start",
		Input: []appwire.InputItem{
			{Type: "text", Text: "process this durable input"},
			{Type: "image", MediaType: "image/png", Data: []byte("image-bytes"), Name: "input.png"},
		},
	}
	accepted, err := sess.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}

	result, claimed, err := sess.ProcessClientMutationStart(context.Background(), nil)
	if err != nil {
		t.Fatalf("ProcessClientMutationStart: %v", err)
	}
	if !claimed {
		t.Fatal("ProcessClientMutationStart reported no durable start")
	}
	if result != "done" {
		t.Fatalf("ProcessClientMutationStart result = %q, want done", result)
	}

	sess.mu.Lock()
	var userTurn *schema.Turn
	for i := range sess.history {
		if sess.history[i].ClientMutationID == params.ClientMutationID &&
			sess.history[i].Kind == schema.TurnUserInput {
			turn := sess.history[i]
			userTurn = &turn
			break
		}
	}
	sess.mu.Unlock()
	if userTurn == nil {
		t.Fatal("durable start produced no identity-bearing user turn")
	}
	if userTurn.StableTurnID != accepted.Turn.ID {
		t.Fatalf("user turn stable ID = %q, want %q", userTurn.StableTurnID, accepted.Turn.ID)
	}
	if userTurn.Message.Role != llm.RoleUser {
		t.Fatalf("user turn role = %q, want %q", userTurn.Message.Role, llm.RoleUser)
	}
	if len(userTurn.Message.Content) != 2 {
		t.Fatalf("user turn content = %#v, want text and image parts", userTurn.Message.Content)
	}
	textPart := userTurn.Message.Content[0]
	if textPart.Kind != llm.ContentText || textPart.Text != "process this durable input" {
		t.Fatalf("user turn text part = %#v, want durable text", textPart)
	}
	imagePart := userTurn.Message.Content[1]
	if imagePart.Kind != llm.ContentImage || imagePart.Image == nil {
		t.Fatalf("user turn image part = %#v, want durable image", imagePart)
	}
	if imagePart.Image.MediaType != "image/png" || string(imagePart.Image.Data) != "image-bytes" {
		t.Fatalf("user turn image = %#v, want durable PNG bytes", imagePart.Image)
	}
}

func TestClientMutation_StartCrashAfterReservationRecoversCompleteIntent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	id := sess.ID()
	params := appwire.TurnStartParams{
		ClientMutationID: "start-reservation-crash",
		Input: []appwire.InputItem{
			{Type: "text", Text: "recover complete reservation"},
			{Type: "image", MediaType: "image/png", Data: []byte("reserved-image"), Name: "reserved.png"},
		},
	}
	injected := errors.New("crash after start reservation")
	sess.clientMutations.Faults.AfterReservation = func() error { return injected }
	if _, err := sess.AcceptClientMutationStart(params); !errors.Is(err, injected) {
		t.Fatalf("AcceptClientMutationStart error = %v, want %v", err, injected)
	}
	reserved := sess.clientMutations.Snapshot()
	record := reserved.Journal[params.ClientMutationID]
	if record.OperationState != mutationstore.OperationInFlight ||
		record.StableTurnID == "" ||
		record.AttemptGeneration != 1 {
		t.Fatalf("reserved start record = %#v", record)
	}
	if reservation, ok := reserved.BudgetReservations[params.ClientMutationID]; !ok ||
		reservation.TurnID != record.StableTurnID ||
		reservation.Slots != 1 {
		t.Fatalf("reserved start budget = %#v, ok=%v", reservation, ok)
	}
	var payload appwire.TurnStartParams
	if err := json.Unmarshal(record.Payload, &payload); err != nil {
		t.Fatalf("decode reserved start payload: %v", err)
	}
	if !reflect.DeepEqual(payload.Input, params.Input) {
		t.Fatalf("reserved start input = %#v, want %#v", payload.Input, params.Input)
	}
	sess.Close()

	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()
	response, err := restored.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatalf("recover reserved start: %v", err)
	}
	if response.Turn.ID != record.StableTurnID {
		t.Fatalf("recovered turn ID = %q, want %q", response.Turn.ID, record.StableTurnID)
	}
	recovered := restored.clientMutations.Snapshot()
	if recovered.Journal[params.ClientMutationID].AttemptGeneration != 2 ||
		!reflect.DeepEqual(recovered.PendingExecutions[params.ClientMutationID].Input, params.Input) {
		t.Fatalf("recovered start snapshot = %#v", recovered)
	}
}

func TestClientMutation_StartClaimedWithoutTranscriptRestoresRunnableSameTurn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	id := sess.ID()
	params := appwire.TurnStartParams{
		ClientMutationID: "start-claimed-recovery",
		Input:            []appwire.InputItem{{Type: "text", Text: "resume claimed start"}},
	}
	started, err := sess.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	claimed, ok, err := sess.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claimClientMutationStart: claimed=%#v ok=%v err=%v", claimed, ok, err)
	}
	sess.Close()

	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()
	snapshot := restored.clientMutations.Snapshot()
	pending := snapshot.PendingExecutions[params.ClientMutationID]
	if pending.Method != mutationstore.MethodStart ||
		pending.ExecutionState != "accepted" ||
		pending.TurnID != started.Turn.ID ||
		!reflect.DeepEqual(pending.Input, params.Input) {
		t.Fatalf("restored claimed start = %#v", pending)
	}
	if _, reserved := snapshot.BudgetReservations[params.ClientMutationID]; !reserved {
		t.Fatal("restored claimed start has no turn-budget reservation")
	}
	if snapshot.AcceptedTurns != 0 {
		t.Fatalf("accepted turns after returning claimed start = %d, want 0", snapshot.AcceptedTurns)
	}
	reclaimed, ok, err := restored.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("reclaim restored start: claimed=%#v ok=%v err=%v", reclaimed, ok, err)
	}
	if reclaimed.ClientMutationID != params.ClientMutationID ||
		reclaimed.StableTurnID != started.Turn.ID ||
		reclaimed.Text != "resume claimed start" {
		t.Fatalf("reclaimed start = %#v, want original logical turn", reclaimed)
	}
}

// TestClientMutation_StartReplayStaysPendingWhileClaimed pins the contract on
// the PRIMARY start path: AcceptClientMutationStart's replay branch copies
// lookup.Record.ProjectionState straight into the receipt
// (session_client_mutation.go's replay-disposition handling), so a turn/start
// retry between claim and transcript incorporation must still read pending.
// The input is durable and claimed, but nothing describes it as visible until
// markClaimedUserTranscriptIncorporated runs; reporting reflected here is the
// exact browser symptom this task exists to fix
// (mutationOutboxIndexedDB.ts:172 retains only on "pending"), reached through
// the primary start entry point rather than the queue path.
func TestClientMutation_StartReplayStaysPendingWhileClaimed(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	params := appwire.TurnStartParams{
		ClientMutationID: "start-claimed-reflection",
		Input:            []appwire.InputItem{{Type: "text", Text: "run me"}},
	}
	if _, err := sess.AcceptClientMutationStart(params); err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	claimed, ok, err := sess.claimClientMutationStart()
	if err != nil || !ok || claimed.ClientMutationID != params.ClientMutationID {
		t.Fatalf("claimClientMutationStart: claimed=%#v ok=%v err=%v", claimed, ok, err)
	}

	replayed, err := sess.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatalf("replay claimed start: %v", err)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed ||
		replayed.Receipt.ProjectionState != appwire.MutationProjectionPending {
		t.Fatalf("claimed start replay receipt = %#v, want replayed/pending", replayed.Receipt)
	}
	snapshot := sess.clientMutations.Snapshot()
	if got := snapshot.PendingExecutions[params.ClientMutationID].ProjectionState; got != appwire.MutationProjectionPending {
		t.Fatalf("claimed start pending projection = %q, want pending", got)
	}
}

func TestClientMutation_StartClaimedWithTranscriptRestoresRunnableWithoutDuplicateAppend(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	id := sess.ID()
	params := appwire.TurnStartParams{
		ClientMutationID: "start-incorporated-recovery",
		Input:            []appwire.InputItem{{Type: "text", Text: "resume after append"}},
	}
	started, err := sess.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	claimed, ok, err := sess.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claimClientMutationStart: claimed=%#v ok=%v err=%v", claimed, ok, err)
	}
	turn := schema.NewTurn(schema.TurnUserInput, buildUserInputMessage(claimed.Text, claimed.Images, nil))
	turn.ClientMutationID = claimed.ClientMutationID
	turn.StableTurnID = claimed.StableTurnID
	if err := sess.appendTurnAfterTranscriptWrite(
		turn,
		func() error { return sess.appendClientMutationTranscriptLocked(turn) },
		func() { sess.history = append(sess.history, turn) },
	); err != nil {
		t.Fatalf("append claimed start: %v", err)
	}
	if err := sess.markClaimedUserTranscriptIncorporated(claimed.ClientMutationID); err != nil {
		t.Fatalf("mark claimed start incorporated: %v", err)
	}
	sess.Close()

	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()
	snapshot := restored.clientMutations.Snapshot()
	pending, ok := snapshot.PendingExecutions[params.ClientMutationID]
	if !ok ||
		pending.Method != mutationstore.MethodStart ||
		pending.ExecutionState != "incorporated" ||
		pending.TurnID != started.Turn.ID ||
		!reflect.DeepEqual(pending.Input, params.Input) {
		t.Fatalf("restored incorporated start = %#v, ok=%v", pending, ok)
	}
	if snapshot.Journal[params.ClientMutationID].OperationState == mutationstore.OperationTerminal {
		t.Fatal("restored incorporated start was terminalized as steering")
	}
	if len(snapshot.SteeringOrder) != 0 || len(restored.SteeringQueueSnapshot()) != 0 {
		t.Fatalf("restored start entered steering projection: order=%v queue=%v",
			snapshot.SteeringOrder, restored.SteeringQueueSnapshot())
	}
	reclaimed, ok, err := restored.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim incorporated start: claimed=%#v ok=%v err=%v", reclaimed, ok, err)
	}
	if reclaimed.ClientMutationID != params.ClientMutationID ||
		reclaimed.StableTurnID != started.Turn.ID {
		t.Fatalf("incorporated recovery claim = %#v", reclaimed)
	}
	// The reclaim above resumes a start whose transcript item was already
	// durably written before the crash (asserted above: ExecutionState
	// "incorporated"). Reclaiming it must not downgrade that already-visible
	// state back to pending -- only a fresh accepted->claimed transition
	// earns a pending write.
	afterReclaim := restored.clientMutations.Snapshot()
	if got := afterReclaim.Journal[params.ClientMutationID].ProjectionState; got != appwire.MutationProjectionReflected {
		t.Fatalf("incorporated start reclaim record projection = %q, want reflected", got)
	}
	if got := afterReclaim.PendingExecutions[params.ClientMutationID].ProjectionState; got != appwire.MutationProjectionReflected {
		t.Fatalf("incorporated start reclaim pending projection = %q, want reflected", got)
	}
	before := countClientMutationTranscriptTurns(t, restored, params.ClientMutationID)
	if err := restored.acceptUserInput(
		withQueuedClientMutation(context.Background(), reclaimed),
		reclaimed.Text,
		reclaimed.Images,
		nil,
		false,
	); err != nil {
		t.Fatalf("resume incorporated start: %v", err)
	}
	after := countClientMutationTranscriptTurns(t, restored, params.ClientMutationID)
	if after != before {
		t.Fatalf("incorporated recovery appended duplicate transcript item: before=%d after=%d", before, after)
	}
}

func TestClientMutation_IncorporationFailureWritesOneFailedIdentityBearingUserItem(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	id := sess.ID()
	params := appwire.TurnStartParams{
		ClientMutationID: "start-incorporation-failure",
		Input:            []appwire.InputItem{{Type: "text", Text: "preserve failed start"}},
	}
	started, err := sess.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	claimed, ok, err := sess.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claimClientMutationStart: claimed=%#v ok=%v err=%v", claimed, ok, err)
	}
	injected := errors.New("deterministic pre-append failure")
	sess.clientMutationPreAppendFailure = func(schema.Turn) error { return injected }

	err = sess.acceptUserInput(
		withQueuedClientMutation(context.Background(), claimed),
		claimed.Text,
		claimed.Images,
		nil,
		false,
	)
	if !errors.Is(err, injected) {
		t.Fatalf("acceptUserInput error = %v, want %v", err, injected)
	}
	snapshot := sess.clientMutations.Snapshot()
	record := snapshot.Journal[params.ClientMutationID]
	if record.OperationState != mutationstore.OperationTerminal ||
		record.ExecutionState != "failed" ||
		record.ProjectionState != appwire.MutationProjectionReflected ||
		len(record.Payload) != 0 {
		t.Fatalf("failed mutation record = %#v", record)
	}
	if _, ok := snapshot.PendingExecutions[params.ClientMutationID]; ok {
		t.Fatal("failed mutation remained runnable")
	}
	if snapshot.ActiveTurnID != "" {
		t.Fatalf("active turn after deterministic failure = %q", snapshot.ActiveTurnID)
	}
	var liveUser, liveFailure int
	for {
		select {
		case event := <-sess.Events():
			switch event.Kind {
			case events.EventUserInput:
				data, _ := event.Data.(events.UserInputData)
				if data.ClientMutationID == params.ClientMutationID && data.StableTurnID == started.Turn.ID {
					liveUser++
				}
			case events.EventError:
				liveFailure++
			}
		default:
			if liveUser != 1 || liveFailure != 1 {
				t.Fatalf("live failed projection: user=%d error=%d, want 1 each", liveUser, liveFailure)
			}
			goto eventsDrained
		}
	}
eventsDrained:
	sess.Close()

	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()
	var userTurns, failureTurns int
	for _, turn := range restored.history {
		if turn.ClientMutationID != params.ClientMutationID {
			continue
		}
		if turn.StableTurnID != started.Turn.ID {
			t.Fatalf("failed transcript stable turn = %q, want %q", turn.StableTurnID, started.Turn.ID)
		}
		switch turn.Kind {
		case schema.TurnUserInput:
			userTurns++
		case schema.TurnFailure:
			failureTurns++
			if turn.Error == nil || turn.Error.Message == "" {
				t.Fatalf("failure turn has no diagnostic: %#v", turn)
			}
		}
	}
	if userTurns != 1 || failureTurns != 1 {
		t.Fatalf("failed transcript items: user=%d failure=%d, want 1 each", userTurns, failureTurns)
	}
	replayed, err := restored.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatalf("replay failed start receipt: %v", err)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed ||
		replayed.Turn.ID != started.Turn.ID {
		t.Fatalf("failed start replay = %#v", replayed)
	}
}

func TestClientMutation_StartTranscriptIOFailureRemainsRunnable(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()
	params := appwire.TurnStartParams{
		ClientMutationID: "start-transcript-io-failure",
		Input:            []appwire.InputItem{{Type: "text", Text: "retry durable append"}},
	}
	started, err := sess.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	claimed, ok, err := sess.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claimClientMutationStart: claimed=%#v ok=%v err=%v", claimed, ok, err)
	}
	injected := errors.New("transcript storage unavailable")
	sess.clientMutationTranscriptAppend = func(schema.Turn) error { return injected }
	err = sess.acceptUserInput(
		withQueuedClientMutation(context.Background(), claimed),
		claimed.Text,
		claimed.Images,
		nil,
		false,
	)
	if !errors.Is(err, injected) {
		t.Fatalf("acceptUserInput error = %v, want %v", err, injected)
	}
	snapshot := sess.clientMutations.Snapshot()
	pending := snapshot.PendingExecutions[params.ClientMutationID]
	if pending.ExecutionState != "accepted" || pending.TurnID != started.Turn.ID {
		t.Fatalf("start after transcript I/O failure = %#v", pending)
	}
	if _, ok := snapshot.BudgetReservations[params.ClientMutationID]; !ok {
		t.Fatal("transcript I/O failure lost start budget reservation")
	}
	if snapshot.Journal[params.ClientMutationID].OperationState != mutationstore.OperationApplied {
		t.Fatalf("transcript I/O failure terminalized start: %#v", snapshot.Journal[params.ClientMutationID])
	}
}

func TestClientMutation_StartTranscriptIOFailureProcessPathRemainsRunnable(t *testing.T) {
	dir := t.TempDir()
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("must not run") }))
	sess, err := NewSession(
		client,
		NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(dir),
		SessionConfig{StateDir: dir, testOnly: testConfig{metaFS: afero.NewMemMapFs()}},
	)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()
	params := appwire.TurnStartParams{
		ClientMutationID: "start-process-transcript-io-failure",
		Input:            []appwire.InputItem{{Type: "text", Text: "retry whole process path"}},
	}
	started, err := sess.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	claimed, ok, err := sess.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claimClientMutationStart: claimed=%#v ok=%v err=%v", claimed, ok, err)
	}
	injected := errors.New("transcript storage unavailable")
	sess.clientMutationTranscriptAppend = func(schema.Turn) error { return injected }
	_, err = sess.processInputKindWithProvenance(
		withQueuedClientMutation(context.Background(), claimed),
		claimed.Text,
		claimed.Images,
		EntryUserInput,
		nil,
	)
	if !errors.Is(err, injected) {
		t.Fatalf("process claimed start error = %v, want %v", err, injected)
	}
	snapshot := sess.clientMutations.Snapshot()
	pending := snapshot.PendingExecutions[params.ClientMutationID]
	if pending.ExecutionState != "accepted" || pending.TurnID != started.Turn.ID {
		t.Fatalf("start after process-level transcript I/O failure = %#v", pending)
	}
	if snapshot.Journal[params.ClientMutationID].OperationState != mutationstore.OperationApplied {
		t.Fatalf("process-level transcript I/O failure terminalized start: %#v", snapshot.Journal[params.ClientMutationID])
	}
}

func TestClientMutation_StartLifecycleTerminalizesAfterRunnerCompletion(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("done") }))
	sess, err := NewSession(
		client,
		withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")),
		execenv.NewLocalExecutionEnvironment(dir),
		SessionConfig{StateDir: dir, testOnly: testConfig{metaFS: afero.NewMemMapFs()}},
	)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()
	params := appwire.TurnStartParams{
		ClientMutationID: "start-runner-terminal",
		Input:            []appwire.InputItem{{Type: "text", Text: "finish this start"}},
	}
	started, err := sess.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	claimed, ok, err := sess.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claimClientMutationStart: claimed=%#v ok=%v err=%v", claimed, ok, err)
	}
	ctx := withQueuedClientMutation(context.Background(), claimed)
	if _, err := sess.processInputKindWithProvenance(
		ctx,
		claimed.Text,
		claimed.Images,
		EntryUserInput,
		nil,
	); err != nil {
		t.Fatalf("process claimed start: %v", err)
	}
	snapshot := sess.clientMutations.Snapshot()
	record := snapshot.Journal[params.ClientMutationID]
	if record.OperationState != mutationstore.OperationTerminal ||
		record.ExecutionState != "terminal" ||
		len(record.Payload) != 0 {
		t.Fatalf("completed start record = %#v", record)
	}
	if snapshot.ActiveTurnID != "" {
		t.Fatalf("active turn after completion = %q", snapshot.ActiveTurnID)
	}
	if _, pending := snapshot.PendingExecutions[params.ClientMutationID]; pending {
		t.Fatal("completed start remained pending")
	}
	replayed, err := sess.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatalf("replay completed start: %v", err)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed ||
		replayed.Turn.ID != started.Turn.ID {
		t.Fatalf("completed start replay = %#v", replayed)
	}
}

func TestClientMutation_IncorporationFailureCrashBoundariesRecoverWithoutDuplicates(t *testing.T) {
	t.Parallel()
	for _, boundary := range []string{"after_user", "after_failure"} {
		t.Run(boundary, func(t *testing.T) {
			dir := t.TempDir()
			sess := newQueuePersistTestSession(t, dir)
			id := sess.ID()
			params := appwire.TurnStartParams{
				ClientMutationID: "start-failure-crash-" + boundary,
				Input:            []appwire.InputItem{{Type: "text", Text: "recover failed start"}},
			}
			started, err := sess.AcceptClientMutationStart(params)
			if err != nil {
				t.Fatalf("AcceptClientMutationStart: %v", err)
			}
			claimed, ok, err := sess.claimClientMutationStart()
			if err != nil || !ok {
				t.Fatalf("claimClientMutationStart: claimed=%#v ok=%v err=%v", claimed, ok, err)
			}
			failure := errors.New("deterministic pre-append failure")
			crash := errors.New("simulated crash at " + boundary)
			sess.clientMutationPreAppendFailure = func(schema.Turn) error { return failure }
			sess.clientMutationFailureRecoveryFault = func(got string) error {
				if got == boundary {
					return crash
				}
				return nil
			}
			err = sess.acceptUserInput(
				withQueuedClientMutation(context.Background(), claimed),
				claimed.Text,
				claimed.Images,
				nil,
				false,
			)
			if !errors.Is(err, failure) || !errors.Is(err, crash) {
				t.Fatalf("acceptUserInput error = %v, want failure and crash", err)
			}
			record := sess.clientMutations.Snapshot().Journal[params.ClientMutationID]
			if record.ExecutionState != "failureRecording" || record.Failure == nil {
				t.Fatalf("crash did not retain failure intent: %#v", record)
			}
			sess.Close()

			restored := restoreQueuePersistTestSession(t, dir, id)
			defer restored.Close()
			var userTurns, failureTurns int
			for _, turn := range restored.history {
				if turn.ClientMutationID != params.ClientMutationID {
					continue
				}
				if turn.StableTurnID != started.Turn.ID {
					t.Fatalf("recovered stable turn = %q, want %q", turn.StableTurnID, started.Turn.ID)
				}
				switch turn.Kind {
				case schema.TurnUserInput:
					userTurns++
				case schema.TurnFailure:
					failureTurns++
				}
			}
			if userTurns != 1 || failureTurns != 1 {
				t.Fatalf("recovered failed transcript items: user=%d failure=%d", userTurns, failureTurns)
			}
			recovered := restored.clientMutations.Snapshot()
			if recovered.Journal[params.ClientMutationID].ExecutionState != "failed" {
				t.Fatalf("recovered failure record = %#v", recovered.Journal[params.ClientMutationID])
			}
			if _, pending := recovered.PendingExecutions[params.ClientMutationID]; pending {
				t.Fatal("recovered failure remained pending")
			}
		})
	}
}

// TestRestoreSession_RestoredTranscriptIncludesClientMutationFailureRecovery
// pins restore-tail transcript visibility across the failure-recovery append:
// the entries restore hands to rearmRootDelegateAttentionFromTranscript and the
// TranscriptEntries count on SessionStart must match what transcriptview.ReadTranscriptFull
// sees in the same file, rather than keeping the pre-recovery list.
func TestRestoreSession_RestoredTranscriptIncludesClientMutationFailureRecovery(t *testing.T) {
	t.Parallel()
	for _, boundary := range []string{"after_user", "after_failure"} {
		t.Run(boundary, func(t *testing.T) {
			dir := t.TempDir()
			sess := newQueuePersistTestSession(t, dir)
			id := sess.ID()
			params := appwire.TurnStartParams{
				ClientMutationID: "start-failure-recovery-visibility-" + boundary,
				Input:            []appwire.InputItem{{Type: "text", Text: "recover failed start for the retained list"}},
			}
			started, err := sess.AcceptClientMutationStart(params)
			if err != nil {
				t.Fatalf("AcceptClientMutationStart: %v", err)
			}
			claimed, ok, err := sess.claimClientMutationStart()
			if err != nil || !ok {
				t.Fatalf("claimClientMutationStart: claimed=%#v ok=%v err=%v", claimed, ok, err)
			}
			failure := errors.New("deterministic pre-append failure")
			crash := errors.New("simulated crash at " + boundary)
			sess.clientMutationPreAppendFailure = func(schema.Turn) error { return failure }
			sess.clientMutationFailureRecoveryFault = func(got string) error {
				if got == boundary {
					return crash
				}
				return nil
			}
			if err := sess.acceptUserInput(
				withQueuedClientMutation(context.Background(), claimed),
				claimed.Text,
				claimed.Images,
				nil,
				false,
			); !errors.Is(err, failure) || !errors.Is(err, crash) {
				t.Fatalf("acceptUserInput error = %v, want failure and crash", err)
			}
			sess.Close()

			var entries []transcript.Entry
			restored := restoreQueuePersistTestSessionWith(t, dir, id, RestoreSessionConfig{
				testOnly: testConfig{
					delegateAttentionFoldEntries: func(got *transcript.Entries) (attentionfold.Fold, error) {
						entries = got.Retained()
						return attentionfold.FromEntries(entries)
					},
				},
			})
			var sessionStartEntries int
			var gotSessionStart bool
			drained := make(chan struct{})
			restored.ConsumeEventsLossless(func(ev events.SessionEvent) {
				if ev.Kind == events.EventSessionStart {
					if data, ok := ev.Data.(events.SessionStartData); ok {
						sessionStartEntries = data.TranscriptEntries
						gotSessionStart = true
					}
				}
			}, func() { close(drained) })
			restored.Close()
			<-drained
			if entries == nil {
				t.Fatal("restore handed over no transcript entries")
			}
			path := transcriptPath(restored.stateDir, restored.id)
			onDisk, err := transcriptview.ReadTranscriptFull(context.Background(), path, "")
			if err != nil {
				t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
			}
			if len(entries) != len(onDisk.Entries) {
				t.Fatalf("retained entries = %d, on-disk entries = %d; the recovery append must be visible to the retained list", len(entries), len(onDisk.Entries))
			}
			if !gotSessionStart || sessionStartEntries != len(onDisk.Entries) {
				t.Fatalf("SessionStart TranscriptEntries = %d (seen=%t), want %d", sessionStartEntries, gotSessionStart, len(onDisk.Entries))
			}
			// Same count and same last turn: the retained list ends where the
			// file ends, so serve's projection fence cannot lag the file. The
			// last turn compared is the last model-history one: the recovered
			// failure's execution ends with a transcript-only completion.
			lastHistory := func(entries []transcript.Entry) transcript.Entry {
				for _, entry := range slices.Backward(entries) {
					if !entry.Turn.Kind.TranscriptOnly() {
						return entry
					}
				}
				return transcript.Entry{}
			}
			lastRetained, lastOnDisk := lastHistory(entries), lastHistory(onDisk.Entries)
			if lastRetained.Turn.StableTurnID != lastOnDisk.Turn.StableTurnID ||
				lastRetained.Turn.Kind != lastOnDisk.Turn.Kind ||
				lastRetained.Turn.ClientMutationID != lastOnDisk.Turn.ClientMutationID {
				t.Fatalf("last retained turn = %#v, want the on-disk last turn %#v", lastRetained.Turn, lastOnDisk.Turn)
			}
			if lastOnDisk.Turn.ClientMutationID != params.ClientMutationID {
				t.Fatalf("on-disk last turn mutation = %q, want the recovered failure %q", lastOnDisk.Turn.ClientMutationID, params.ClientMutationID)
			}
			if lastOnDisk.Turn.StableTurnID != started.Turn.ID {
				t.Fatalf("on-disk last stable turn = %q, want %q", lastOnDisk.Turn.StableTurnID, started.Turn.ID)
			}
		})
	}
}

func TestRecoverClientMutationFailuresNil(t *testing.T) {
	t.Parallel()
	var s *Session
	if err := s.recoverClientMutationFailures(true); err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
}

func TestRecoverClientMutationFailuresNilStore(t *testing.T) {
	t.Parallel()
	s := &Session{}
	if err := s.recoverClientMutationFailures(true); err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
}
