package server

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func TestAppWireMutationResponseLossRetriesOnce(t *testing.T) {
	sess := newMutationReplaySession(t)

	// Started for its side effect: several cases below need the session to be
	// processing, and this is what makes it so.
	_, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID:   "start-active-turn",
		ExpectedInstanceID: sess.ID(),
		Input:              []appwire.InputItem{{Type: "text", Text: "keep the turn active"}},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	params := appwire.TurnQueueParams{
		Ref:                "local:" + sess.ID(),
		ClientMutationID:   "queue-after-response-loss",
		ExpectedInstanceID: sess.ID(),
		Input:              []appwire.InputItem{{Type: "text", Text: "queued exactly once"}},
	}

	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", sess.ID())
	srv.SetRetrySafeTurnFunctions(RetrySafeTurnFunctions{
		Queue: sess.AcceptClientMutationQueue,
	})

	firstConn := newAppWireTestConn(t, srv)
	firstConn.send(appwire.MethodTurnQueue, params) // The response is lost after the daemon handles the request.

	retryConn := newAppWireTestConn(t, srv)
	response := appWireCall[appwire.TurnQueueResponse](t, retryConn, appwire.MethodTurnQueue, params)
	if response.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("retry disposition = %q, want %q", response.Receipt.Disposition, appwire.MutationDispositionReplayed)
	}
	if got := queueTexts(sess); len(got) != 1 || got[0] != "queued exactly once" {
		t.Fatalf("queue texts after response loss retry = %#v, want one queued effect", got)
	}
}

// TestAppWireMutationSkillInputResponseLossRetriesOnce is the skill-selection
// counterpart of TestAppWireMutationResponseLossRetriesOnce: a queue payload
// carrying a canonical skill selection executes exactly once across a lost
// response and its replay, and the durable queued entry keeps the selection
// for consumption.
func TestAppWireMutationSkillInputResponseLossRetriesOnce(t *testing.T) {
	sess := newMutationReplaySession(t)

	// Started for its side effect: several cases below need the session to be
	// processing, and this is what makes it so.
	_, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID:   "start-active-turn-skill",
		ExpectedInstanceID: sess.ID(),
		Input:              []appwire.InputItem{{Type: "text", Text: "keep the turn active"}},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	input := []appwire.InputItem{
		{Type: "text", Text: "queued exactly once"},
		{Type: "skill", Name: "pkg:probe"},
	}
	params := appwire.TurnQueueParams{
		Ref:                "local:" + sess.ID(),
		ClientMutationID:   "queue-skill-after-response-loss",
		ExpectedInstanceID: sess.ID(),
		Input:              input,
	}

	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", sess.ID())
	srv.SetRetrySafeTurnFunctions(RetrySafeTurnFunctions{
		Queue: sess.AcceptClientMutationQueue,
	})

	firstConn := newAppWireTestConn(t, srv)
	firstConn.send(appwire.MethodTurnQueue, params) // The response is lost after the daemon handles the request.

	retryConn := newAppWireTestConn(t, srv)
	response := appWireCall[appwire.TurnQueueResponse](t, retryConn, appwire.MethodTurnQueue, params)
	if response.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("retry disposition = %q, want %q", response.Receipt.Disposition, appwire.MutationDispositionReplayed)
	}
	if got := queueTexts(sess); len(got) != 1 || got[0] != "queued exactly once" {
		t.Fatalf("queue texts after response loss retry = %#v, want one queued effect", got)
	}
	// The retried queue effect keeps the canonical selection for consumption.
	_, pending := sess.ClientMutationProjection()
	var selected []appwire.InputItem
	for _, mutation := range pending {
		if mutation.ClientMutationID == params.ClientMutationID {
			selected = mutation.Input
		}
	}
	if len(selected) == 0 {
		t.Fatalf("retried queue mutation %q is absent from the pending projection", params.ClientMutationID)
	}
	if !slices.EqualFunc(selected, input, func(a, b appwire.InputItem) bool {
		return a.Type == b.Type && a.Text == b.Text && a.Name == b.Name
	}) {
		t.Fatalf("retried queue input = %#v, want %#v", selected, input)
	}
}

func TestAppWireMutationReplayTable(t *testing.T) {
	tests := []struct {
		name   string
		method string
		setup  func(*testing.T, *agent.Session, *int) any
		assert func(*testing.T, *agent.Session, *int, appwire.Message)
	}{
		{
			name:   "start",
			method: appwire.MethodTurnStart,
			setup: func(_ *testing.T, sess *agent.Session, _ *int) any {
				return appwire.TurnStartParams{
					ClientMutationID:   "replay-start",
					ExpectedInstanceID: sess.ID(),
					Ref:                "local:" + sess.ID(),
					Input:              []appwire.InputItem{{Type: "text", Text: "start once"}},
				}
			},
			assert: func(t *testing.T, _ *agent.Session, _ *int, response appwire.Message) {
				result := response.Response.Result.(appwire.TurnStartResponse)
				if result.Turn.ID == "" {
					t.Fatal("replayed start returned no stable turn")
				}
			},
		},
		{
			name:   "steer",
			method: appwire.MethodTurnSteer,
			setup: func(t *testing.T, sess *agent.Session, _ *int) any {
				acceptMutationReplayActiveTurn(t, sess)
				return appwire.TurnSteerParams{
					ClientMutationID:   "replay-steer",
					ExpectedInstanceID: sess.ID(),
					Ref:                "local:" + sess.ID(),
					Input:              []appwire.InputItem{{Type: "text", Text: "steer once"}},
				}
			},
			assert: func(t *testing.T, sess *agent.Session, _ *int, _ appwire.Message) {
				steering := steeringInputs(sess)
				if len(steering) != 1 || len(steering[0]) != 1 || steering[0][0].Text != "steer once" {
					t.Fatalf("steering effects = %+v, want one", steering)
				}
			},
		},
		{
			name:   "queue",
			method: appwire.MethodTurnQueue,
			setup: func(t *testing.T, sess *agent.Session, _ *int) any {
				acceptMutationReplayActiveTurn(t, sess)
				return appwire.TurnQueueParams{
					ClientMutationID:   "replay-queue",
					ExpectedInstanceID: sess.ID(),
					Ref:                "local:" + sess.ID(),
					Input:              []appwire.InputItem{{Type: "text", Text: "queue once"}},
				}
			},
			assert: func(t *testing.T, sess *agent.Session, _ *int, _ appwire.Message) {
				if texts := queueTexts(sess); len(texts) != 1 || texts[0] != "queue once" {
					t.Fatalf("queue effects = %#v, want one", texts)
				}
			},
		},
		{
			name:   "drain",
			method: appwire.MethodTurnDrainAsSteer,
			setup: func(t *testing.T, sess *agent.Session, _ *int) any {
				acceptMutationReplayActiveTurn(t, sess)
				if err := enqueueText(sess, "drain once"); err != nil {
					t.Fatalf("Enqueue: %v", err)
				}
				return appwire.TurnDrainAsSteerParams{
					ClientMutationID:      "replay-drain",
					ExpectedInstanceID:    sess.ID(),
					Ref:                   "local:" + sess.ID(),
					ExpectedQueueRevision: 1,
				}
			},
			assert: func(t *testing.T, sess *agent.Session, _ *int, _ appwire.Message) {
				steering := steeringInputs(sess)
				if len(queueTexts(sess)) != 0 || len(steering) != 1 || len(steering[0]) != 1 || steering[0][0].Text != "drain once" {
					t.Fatalf("drain effects: queue=%#v steering=%+v", queueTexts(sess), steering)
				}
			},
		},
		{
			name:   "promote",
			method: appwire.MethodTurnPromoteQueuedAsSteer,
			setup: func(t *testing.T, sess *agent.Session, _ *int) any {
				acceptMutationReplayActiveTurn(t, sess)
				if err := enqueueText(sess, "promote once"); err != nil {
					t.Fatalf("Enqueue: %v", err)
				}
				return appwire.TurnPromoteQueuedAsSteerParams{
					ClientMutationID:   "replay-promote",
					ExpectedInstanceID: sess.ID(),
					Ref:                "local:" + sess.ID(),
					Index:              0,
					ExpectedEntryID:    queueIDs(sess)[0],
				}
			},
			assert: func(t *testing.T, sess *agent.Session, _ *int, _ appwire.Message) {
				steering := steeringInputs(sess)
				if len(queueTexts(sess)) != 0 || len(steering) != 1 || len(steering[0]) != 1 || steering[0][0].Text != "promote once" {
					t.Fatalf("promote effects: queue=%#v steering=%+v", queueTexts(sess), steering)
				}
			},
		},
		{
			name:   "cancel",
			method: appwire.MethodTurnCancelQueued,
			setup: func(t *testing.T, sess *agent.Session, _ *int) any {
				if err := enqueueText(sess, "cancel once"); err != nil {
					t.Fatalf("Enqueue: %v", err)
				}
				return appwire.TurnCancelQueuedParams{
					ClientMutationID:   "replay-cancel",
					ExpectedInstanceID: sess.ID(),
					Ref:                "local:" + sess.ID(),
					Index:              0,
					ExpectedEntryID:    queueIDs(sess)[0],
				}
			},
			assert: func(t *testing.T, sess *agent.Session, _ *int, response appwire.Message) {
				result := response.Response.Result.(appwire.TurnCancelQueuedResponse)
				if result.RemovedText != "cancel once" || len(queueTexts(sess)) != 0 {
					t.Fatalf("cancel result=%+v queue=%#v", result, queueTexts(sess))
				}
			},
		},
		{
			name:   "interrupt",
			method: appwire.MethodTurnInterrupt,
			setup: func(t *testing.T, sess *agent.Session, _ *int) any {
				// Called for its side effect: an interrupt needs the session to
				// be processing, and this is what starts a turn.
				acceptMutationReplayActiveTurn(t, sess)
				return appwire.TurnInterruptParams{
					ClientMutationID:   "replay-interrupt",
					ExpectedInstanceID: sess.ID(),
					Ref:                "local:" + sess.ID(),
				}
			},
			assert: func(t *testing.T, _ *agent.Session, interrupts *int, _ appwire.Message) {
				if *interrupts != 1 {
					t.Fatalf("interrupt callback count = %d, want 1", *interrupts)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sess := newMutationReplaySession(t)
			interrupts := 0
			params := tt.setup(t, sess, &interrupts)
			srv := NewServer(ServerConfig{})
			setAppIdentity(t, srv, "local", sess.ID())
			srv.SetRetrySafeTurnFunctions(RetrySafeTurnFunctions{
				Start:   sess.AcceptClientMutationStart,
				Steer:   sess.AcceptClientMutationSteer,
				Queue:   sess.AcceptClientMutationQueue,
				Drain:   sess.AcceptClientMutationDrainAsSteer,
				Promote: sess.AcceptClientMutationPromoteQueuedAsSteer,
				Cancel:  sess.AcceptClientMutationCancelQueued,
				Interrupt: func(ctx context.Context, params appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error) {
					return sess.InterruptClientMutation(ctx, params, func() { interrupts++ })
				},
			})

			first := newAppWireTestConn(t, srv)
			appWireResponse(t, first, tt.method, params)

			retryConnection := newAppWireTestConn(t, srv)
			replayed := appWireResponse(t, retryConnection, tt.method, params)
			if receipt := mutationReplayReceipt(t, replayed.Response.Result); receipt.Disposition != appwire.MutationDispositionReplayed {
				t.Fatalf("retry receipt = %+v, want replayed", receipt)
			}
			tt.assert(t, sess, &interrupts, replayed)
		})
	}
}

func TestAppWireMutationPayloadMismatchIsInvalidRequest(t *testing.T) {
	sess := newMutationReplaySession(t)
	acceptMutationReplayActiveTurn(t, sess)
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", sess.ID())
	srv.SetRetrySafeTurnFunctions(RetrySafeTurnFunctions{
		Queue: sess.AcceptClientMutationQueue,
	})
	conn := newAppWireTestConn(t, srv)
	params := appwire.TurnQueueParams{
		ClientMutationID:   "reused-mutation-id",
		ExpectedInstanceID: sess.ID(),
		Ref:                "local:" + sess.ID(),
		Input:              []appwire.InputItem{{Type: "text", Text: "first payload"}},
	}
	appWireResponse(t, conn, appwire.MethodTurnQueue, params)
	params.Input[0].Text = "different payload"
	mismatch := appWireCallError(t, conn, appwire.MethodTurnQueue, params)
	if mismatch.Code != appwire.CodeInvalidRequest {
		t.Fatalf("mismatch response = %#v, want InvalidRequest", mismatch)
	}
	if texts := queueTexts(sess); len(texts) != 1 || texts[0] != "first payload" {
		t.Fatalf("queue effects after mismatch = %#v, want original only", texts)
	}
}

func TestAppWireMutationHandlersRejectNonCanonicalInputShapes(t *testing.T) {
	inputs := []struct {
		name  string
		input []appwire.InputItem
	}{
		{"empty type", []appwire.InputItem{{Text: "legacy"}}},
		{"legacy text", []appwire.InputItem{{Type: "input_text", Text: "legacy"}}},
		{"legacy image", []appwire.InputItem{{Type: "input_image", MediaType: "image/png", Data: []byte("legacy")}}},
		{"unsupported", []appwire.InputItem{{Type: "audio", Data: []byte("unsupported")}}},
	}
	for _, input := range inputs {
		t.Run(input.name, func(t *testing.T) {
			called := 0
			srv := NewServer(ServerConfig{})
			setAppIdentity(t, srv, "local", "th_1")
			srv.SetRetrySafeTurnFunctions(RetrySafeTurnFunctions{
				Start: func(appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
					called++
					return appwire.TurnStartResponse{}, nil
				},
				Steer: func(appwire.TurnSteerParams) (appwire.TurnSteerResponse, error) {
					called++
					return appwire.TurnSteerResponse{}, nil
				},
				Queue: func(appwire.TurnQueueParams) (appwire.TurnQueueResponse, error) {
					called++
					return appwire.TurnQueueResponse{}, nil
				},
				Drain: func(appwire.TurnDrainAsSteerParams) (appwire.TurnDrainAsSteerResponse, error) {
					called++
					return appwire.TurnDrainAsSteerResponse{}, nil
				},
			})
			requests := []struct {
				name   string
				method string
				params any
			}{
				{"start", appwire.MethodTurnStart, appwire.TurnStartParams{ClientMutationID: "start", ExpectedInstanceID: "th_1", Input: input.input}},
				{"steer", appwire.MethodTurnSteer, appwire.TurnSteerParams{ClientMutationID: "steer", ExpectedInstanceID: "th_1", Input: input.input}},
				{"queue", appwire.MethodTurnQueue, appwire.TurnQueueParams{ClientMutationID: "queue", ExpectedInstanceID: "th_1", Input: input.input}},
				{"drain", appwire.MethodTurnDrainAsSteer, appwire.TurnDrainAsSteerParams{ClientMutationID: "drain", ExpectedInstanceID: "th_1", Input: input.input}},
			}
			for _, request := range requests {
				t.Run(request.name, func(t *testing.T) {
					conn := newAppWireTestConn(t, srv)
					wire := appWireCallError(t, conn, request.method, request.params)
					if wire.Code != appwire.CodeInvalidParams {
						t.Fatalf("error = %+v, want InvalidParams", wire)
					}
				})
			}
			if called != 0 {
				t.Fatalf("authoritative mutation callbacks called %d times for invalid input", called)
			}
		})
	}
}

func TestAppWireMutationPersistenceFailureCanRecoverInProcess(t *testing.T) {
	sess := newMutationReplaySession(t)
	acceptMutationReplayActiveTurn(t, sess)
	attempts := 0
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", sess.ID())
	srv.SetRetrySafeTurnFunctions(RetrySafeTurnFunctions{
		Queue: func(params appwire.TurnQueueParams) (appwire.TurnQueueResponse, error) {
			attempts++
			if attempts == 1 {
				return appwire.TurnQueueResponse{}, errors.New("journal write failed")
			}
			return sess.AcceptClientMutationQueue(params)
		},
	})
	conn := newAppWireTestConn(t, srv)
	params := appwire.TurnQueueParams{
		ClientMutationID:   "recover-after-persistence",
		ExpectedInstanceID: sess.ID(),
		Ref:                "local:" + sess.ID(),
		Input:              []appwire.InputItem{{Type: "text", Text: "apply after recovery"}},
	}
	failed := appWireCallError(t, conn, appwire.MethodTurnQueue, params)
	data, ok := failed.Data.(appwire.ErrorData)
	if !ok ||
		data.EvenerErrorInfo != appwire.ErrorMutationOutcomeUnknown ||
		data.ClientMutationID != params.ClientMutationID ||
		data.MutationOutcome != appwire.MutationOutcomeUnknown ||
		data.RetryDisposition != appwire.RetryDispositionBlocked ||
		data.Cause != "persistenceUnavailable" {
		t.Fatalf("persistence error = %#v", failed)
	}

	recovered := appWireCall[appwire.TurnQueueResponse](t, conn, appwire.MethodTurnQueue, params)
	if receipt := recovered.Receipt; receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("recovery receipt = %+v, want applied", receipt)
	}
	if texts := queueTexts(sess); len(texts) != 1 || texts[0] != "apply after recovery" {
		t.Fatalf("recovery effects = %#v, want one", texts)
	}
}

func TestAppWireMutationTerminalRejectionReplays(t *testing.T) {
	sess := newMutationReplaySession(t)
	acceptMutationReplayActiveTurn(t, sess)
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", sess.ID())
	srv.SetRetrySafeTurnFunctions(RetrySafeTurnFunctions{
		Cancel: sess.AcceptClientMutationCancelQueued,
	})
	conn := newAppWireTestConn(t, srv)
	// Cancelling past the end of an empty queue is a terminal rejection, and the
	// index is a precondition that names a real object -- unlike a turn id,
	// which control mutations no longer carry.
	params := appwire.TurnCancelQueuedParams{
		ClientMutationID:   "terminal-rejection",
		ExpectedInstanceID: sess.ID(),
		Ref:                "local:" + sess.ID(),
		Index:              7,
		ExpectedEntryID:    "qe_gone",
	}
	for requestID := int64(2); requestID <= 3; requestID++ {
		rejected := appWireCallError(t, conn, appwire.MethodTurnCancelQueued, params)
		if rejected.Code != appwire.CodeConflict {
			t.Fatalf("rejection %d = %#v, want Conflict", requestID, rejected)
		}
		data, ok := rejected.Data.(appwire.ErrorData)
		if !ok ||
			data.ClientMutationID != params.ClientMutationID ||
			data.MutationOutcome != appwire.MutationOutcomeNotAccepted ||
			data.RetryDisposition != appwire.RetryDispositionNone {
			t.Fatalf("rejection %d data = %#v", requestID, rejected.Data)
		}
	}
	if texts := queueTexts(sess); len(texts) != 0 {
		t.Fatalf("terminal rejection produced effects: %#v", texts)
	}
}

func newMutationReplaySession(t *testing.T) *agent.Session {
	t.Helper()
	sess, script, _, _ := newScriptedSession(t)
	release := make(chan struct{})
	var releaseOnce sync.Once
	var block func(llm.Request) (llm.Response, error)
	block = func(llm.Request) (llm.Response, error) {
		script.script(block)
		<-release
		return llm.Response{}, context.Canceled
	}
	script.script(block)
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		sess.Close()
	})
	return sess
}

func newMutationReplaySessionWithAdapter(t *testing.T, adapter llm.ProviderAdapter) *agent.Session {
	t.Helper()
	stateDir := t.TempDir()
	client := llm.NewClient()
	client.Register(adapter)
	sess, err := agent.NewSession(
		client,
		provider.NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(stateDir),
		agent.SessionConfig{StateDir: stateDir},
	)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	sess.SetClientMutationStartWakeFunc(func() {})
	t.Cleanup(func() { sess.Close() })
	return sess
}

func acceptMutationReplayActiveTurn(t *testing.T, sess *agent.Session) string {
	t.Helper()
	response, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID:   "active-" + t.Name(),
		ExpectedInstanceID: sess.ID(),
		Input:              []appwire.InputItem{{Type: "text", Text: "active turn"}},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	return response.Turn.ID
}

func mutationReplayReceipt(t *testing.T, result any) appwire.MutationReceipt {
	t.Helper()
	switch response := result.(type) {
	case appwire.TurnStartResponse:
		return response.Receipt
	case appwire.TurnSteerResponse:
		return response.Receipt
	case appwire.TurnQueueResponse:
		return response.Receipt
	case appwire.TurnDrainAsSteerResponse:
		return response.Receipt
	case appwire.TurnPromoteQueuedAsSteerResponse:
		return response.Receipt
	case appwire.TurnCancelQueuedResponse:
		return response.Receipt
	case appwire.TurnInterruptResponse:
		return response.Receipt
	default:
		t.Fatalf("unexpected mutation response type %T", result)
		return appwire.MutationReceipt{}
	}
}

func initializeMutationRecoveryConnection(t *testing.T, conn appWireMessageConn) {
	t.Helper()
	initializeAppWireConn(context.Background(), t, conn)
}
