package appsource

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/rendezvous"
)

func sessionToolsBindingEntry() rendezvous.Entry {
	return rendezvous.Entry{
		Protocol: appwire.ProtocolVersion, Endpoint: "ws://daemon", SourceID: "local",
		ThreadID: "thread", SessionID: "instance", InstanceID: "instance", WorkspaceRef: "local:thread",
	}
}

func newSessionToolsBindingSource(t *testing.T, entry rendezvous.Entry) *LocalDaemonSource {
	t.Helper()
	source := NewLocalDaemonSourceWithEntries("local", func() []LocalDaemonEntry {
		return []LocalDaemonEntry{{Entry: entry}}
	}, nil)
	source.SetSessionTools(func(appwire.SessionBinding) (appwire.SessionHubClient, error) {
		return bindingTestOwner{}, nil
	}, func() (string, error) { return "hub-local", nil })
	return source
}

func startSessionToolsOwner(t *testing.T, source *LocalDaemonSource) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		source.RunSessionTools(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		// TRIPWIRE: every exit cancels and joins the RunSessionTools owner.
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("RunSessionTools did not stop during cleanup")
		}
	})
}

type sessionToolsBindingDaemon struct {
	features     appwire.FeatureSet
	bindRequests atomic.Int32
	onBind       func(ctx context.Context, attempt int, binding appwire.SessionBinding, transport *scriptedAppwireTransport) (any, error)
	onThreadRead func(params appwire.ThreadReadParams, transport *scriptedAppwireTransport) (appwire.ThreadReadResponse, error)
	onTurnStart  func(params appwire.TurnStartParams, transport *scriptedAppwireTransport) (any, error)
	onTurnQueue  func(params appwire.TurnQueueParams, transport *scriptedAppwireTransport) (any, error)
	// sessionMessages counts delivery requests the daemon was asked, and
	// onSessionMessage answers one.
	sessionMessages  atomic.Int32
	onSessionMessage func(params appwire.SessionMessageDeliverParams, transport *scriptedAppwireTransport) (any, error)
}

func sessionToolsRelayReadResponse() appwire.ThreadReadResponse {
	return appwire.ThreadReadResponse{Thread: appwire.Thread{
		ID: "instance", Source: "local",
		Evener: appwire.EvenerThread{Ref: "local:thread", InstanceID: "instance"},
	}}
}

func (d *sessionToolsBindingDaemon) dial(context.Context, string, *http.Client, http.Header) (appwire.Transport, error) {
	transport := newScriptedAppwireTransport(nil)
	transport.send = func(ctx context.Context, message appwire.Message) error {
		if message.Request == nil {
			return nil
		}
		request := message.Request
		var response any
		var err error
		switch request.Method {
		case appwire.MethodInitialize:
			response = appwire.InitializeResponse{ProtocolVersion: appwire.ProtocolVersion, Features: d.features}
		case appwire.MethodRuntimeSessionBind:
			var binding appwire.SessionBinding
			if err = json.Unmarshal(request.Params, &binding); err == nil {
				attempt := int(d.bindRequests.Add(1))
				if d.onBind != nil {
					response, err = d.onBind(ctx, attempt, binding, transport)
				} else {
					response = binding
				}
			}
		case appwire.MethodThreadRead:
			var params appwire.ThreadReadParams
			if err = json.Unmarshal(request.Params, &params); err == nil {
				if d.onThreadRead != nil {
					response, err = d.onThreadRead(params, transport)
				} else {
					response = sessionToolsRelayReadResponse()
				}
			}
		case appwire.MethodTurnStart:
			var params appwire.TurnStartParams
			if err = json.Unmarshal(request.Params, &params); err == nil {
				if d.onTurnStart != nil {
					response, err = d.onTurnStart(params, transport)
				} else {
					err = errors.New("unexpected AppWire method")
				}
			}
		case appwire.MethodTurnQueue:
			var params appwire.TurnQueueParams
			if err = json.Unmarshal(request.Params, &params); err == nil {
				if d.onTurnQueue != nil {
					response, err = d.onTurnQueue(params, transport)
				} else {
					err = errors.New("unexpected AppWire method")
				}
			}
		case appwire.MethodEvenerSessionMessage:
			d.sessionMessages.Add(1)
			if d.onSessionMessage != nil {
				var params appwire.SessionMessageDeliverParams
				if err = json.Unmarshal(request.Params, &params); err == nil {
					response, err = d.onSessionMessage(params, transport)
				}
			} else {
				err = errors.New("unexpected AppWire method")
			}
		default:
			err = errors.New("unexpected AppWire method")
		}
		return transport.reply(request, response, err)
	}
	return transport, nil
}

func TestSessionToolsBindingRequiresNegotiatedBind(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		sessionTools   bool
		bindReject     bool
		managerAllowed bool
		wantHubID      string
	}{
		{name: "feature unavailable", wantHubID: "hub-local"},
		{name: "bind rejected", sessionTools: true, bindReject: true},
		{name: "negotiated binding", sessionTools: true, managerAllowed: true, wantHubID: "hub-local"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := sessionToolsBindingEntry()
			source := newSessionToolsBindingSource(t, entry)
			wanted := source.threadFromEntry(LocalDaemonEntry{Entry: entry})
			if wanted.Evener.InstanceID != entry.SessionID {
				t.Fatalf("wanted instance = %q, binding instance = %q", wanted.Evener.InstanceID, entry.SessionID)
			}
			daemon := &sessionToolsBindingDaemon{
				features: appwire.FeatureSet{SessionTools: tc.sessionTools, TurnStart: true},
				onBind: func(_ context.Context, _ int, binding appwire.SessionBinding, _ *scriptedAppwireTransport) (any, error) {
					if tc.bindReject {
						return nil, appwire.Unavailable("binding refused")
					}
					return binding, nil
				},
				onTurnStart: func(appwire.TurnStartParams, *scriptedAppwireTransport) (any, error) {
					return appwire.TurnStartResponse{}, nil
				},
			}
			source.dial = daemon.dial

			ref, err := appwire.ParseRef("local:thread")
			if err != nil {
				t.Fatal(err)
			}
			lease, err := source.AcquireRelaySession(ref)
			if err != nil {
				t.Fatalf("acquire relay: %v", err)
			}
			t.Cleanup(lease.Close)
			read, err := lease.Read(t.Context(), appwire.ThreadReadParams{Ref: ref.String()})
			if err != nil {
				t.Fatalf("read through negotiated connection: %v", err)
			}
			if read.Handoff != nil {
				read.Handoff.Commit()
			}

			source.sessionToolsMu.Lock()
			published := source.sessionToolsConnections[ref.String()].binding
			source.sessionToolsMu.Unlock()

			managerProof := &appwire.SessionActorProof{CallerRef: "local:manager", Actor: appwire.SessionActor{Kind: "manager"}}
			mutation := appwire.TurnStartParams{
				Ref: ref.String(), ThreadID: "instance", ExpectedInstanceID: "instance",
				ClientMutationID: "mutation-id", Input: []appwire.InputItem{{Type: "text", Text: "sentinel"}},
				ManagerProof: managerProof,
			}
			if tc.managerAllowed {
				if _, err := source.StartTurnAtEntry(t.Context(), entry, mutation); err != nil {
					t.Fatalf("Manager mutation through negotiated binding: %v", err)
				}
			} else if _, err := source.StartTurnAtEntry(t.Context(), entry, mutation); err == nil {
				t.Fatal("Manager mutation accepted without a successful SessionTools bind")
			}
			if published.HubID != tc.wantHubID {
				t.Fatalf("published HubID = %q, want %q", published.HubID, tc.wantHubID)
			}
			if tc.managerAllowed {
				if published.BindingID == "" {
					t.Fatal("successful SessionTools bind did not publish binding ID")
				}
			} else if published.BindingID != "" {
				t.Fatal("unadmitted SessionTools connection published a binding ID")
			}

			// Human input has no ManagerProof and remains on the ordinary relay path.
			mutation.ManagerProof = nil
			if _, err := source.StartTurnAtEntry(t.Context(), entry, mutation); err != nil {
				t.Fatalf("human mutation without ManagerProof: %v", err)
			}
			if got := daemon.bindRequests.Load(); got != boolCount(tc.sessionTools) {
				t.Fatalf("runtime-session-bind calls = %d, want %d", got, boolCount(tc.sessionTools))
			}
		})
	}
}

func TestLocalDaemonSessionToolsSupportUsesNegotiatedFeature(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		supported bool
	}{
		{name: "old daemon"},
		{name: "upgraded daemon", supported: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := rendezvous.Entry{Protocol: appwire.ProtocolVersion, Endpoint: "ws://daemon", SourceID: "local", ThreadID: "thread", SessionID: "instance", WorkspaceRef: "local:thread"}
			source := newSessionToolsBindingSource(t, entry)
			daemon := &sessionToolsBindingDaemon{
				features: appwire.FeatureSet{SessionTools: tc.supported},
				onThreadRead: func(appwire.ThreadReadParams, *scriptedAppwireTransport) (appwire.ThreadReadResponse, error) {
					return appwire.ThreadReadResponse{Thread: appwire.Thread{ID: "instance", SessionID: "instance", Evener: appwire.EvenerThread{Ref: "local:thread", InstanceID: "instance"}}}, nil
				},
			}
			source.dial = daemon.dial
			ref, _ := appwire.ParseRef("local:thread")
			lease, err := source.AcquireRelaySession(ref)
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Close()
			if _, err := lease.Read(t.Context(), appwire.ThreadReadParams{Ref: ref.String()}); err != nil {
				t.Fatal(err)
			}
			got, known := source.SessionToolsSupported(ref)
			if !known || got != tc.supported {
				t.Fatalf("negotiated support = (%t, %t), want (%t, true)", got, known, tc.supported)
			}
		})
	}
}

// A message to a session whose daemon negotiated its relay without session
// tools is refused as not delivered before any delivery request reaches the
// daemon. A daemon with the tools that loses the delivery's answer leaves the
// outcome unknown.
func TestSessionMessageToADaemonWithoutSessionToolsIsRefused(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		sessionTools bool
		wantRefused  bool
		wantAsked    int32
	}{
		{name: "daemon without session tools", wantRefused: true},
		{name: "answer lost", sessionTools: true, wantAsked: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			entry := sessionToolsBindingEntry()
			source := newSessionToolsBindingSource(t, entry)
			daemon := &sessionToolsBindingDaemon{
				features: appwire.FeatureSet{SessionTools: tc.sessionTools},
				onSessionMessage: func(appwire.SessionMessageDeliverParams, *scriptedAppwireTransport) (any, error) {
					return nil, appwire.Unavailable("receipt lost")
				},
			}
			source.dial = daemon.dial
			ref, err := appwire.ParseRef("local:thread")
			if err != nil {
				t.Fatal(err)
			}
			lease, err := source.AcquireRelaySession(ref)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(lease.Close)
			read, err := lease.Read(t.Context(), appwire.ThreadReadParams{Ref: ref.String()})
			if err != nil {
				t.Fatal(err)
			}
			if read.Handoff != nil {
				read.Handoff.Commit()
			}

			_, err = source.DeliverSessionMessage(t.Context(), appwire.SessionMessageDeliverParams{
				Ref: ref.String(), ClientMutationID: "m1", Text: "hello",
				Proof: &appwire.SessionActorProof{CallerRef: "local:caller", Actor: appwire.SessionActor{Kind: "peer"}},
			}, func(string) string { return entry.SessionID })
			if err == nil {
				t.Fatal("the delivery was accepted")
			}
			wire, ok := errors.AsType[appwire.WireError](err)
			data, _ := appwire.DecodedErrorData(wire.Data)
			refused := ok && (data.MutationOutcome == appwire.MutationOutcomeNotAccepted || data.MutationOutcome == appwire.MutationOutcomeTargetDeleted)
			if refused != tc.wantRefused {
				t.Errorf("definite refusal = %t for %v, want %t", refused, err, tc.wantRefused)
			}
			if got := daemon.sessionMessages.Load(); got != tc.wantAsked {
				t.Errorf("the daemon was asked %d deliveries, want %d", got, tc.wantAsked)
			}
		})
	}
}

func boolCount(value bool) int32 {
	if value {
		return 1
	}
	return 0
}

type bindingTestOwner struct{}

func (bindingTestOwner) State(context.Context) (appwire.ManagerView, error) {
	return appwire.ManagerView{Manager: true}, nil
}
func (bindingTestOwner) Invoke(context.Context, appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	return appwire.SessionOperationResponse{}, nil
}
func (bindingTestOwner) Watch(context.Context, appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	return nil, nil
}
func TestSessionToolsRejectedBindRecoversThroughRunOwner(t *testing.T) {
	entry := sessionToolsBindingEntry()
	source := newSessionToolsBindingSource(t, entry)
	wanted := source.threadFromEntry(LocalDaemonEntry{Entry: entry})
	if wanted.Evener.InstanceID != entry.SessionID {
		t.Fatalf("wanted instance = %q, binding instance = %q", wanted.Evener.InstanceID, entry.SessionID)
	}
	firstBindAttempt := make(chan struct{}, 1)
	releaseFirstBind := make(chan struct{})
	secondBindAttempt := make(chan struct{}, 1)
	releaseSecondBind := make(chan struct{})
	recoveredRead := make(chan struct{}, 1)
	// recoveredBindingIDs is the set of binding IDs the daemon successfully
	// negotiated after the refusal. The paced recovery and a concurrent
	// Manager read can each dial, so "the" recovered binding is a set, and a
	// proof naming any of them is a proof through recovery.
	var recoveredBindingIDs sync.Map
	managerTurnBindingID := make(chan string, 1)
	var daemon *sessionToolsBindingDaemon
	daemon = &sessionToolsBindingDaemon{
		features: appwire.FeatureSet{SessionTools: true, TurnStart: true},
		onBind: func(ctx context.Context, attempt int, binding appwire.SessionBinding, _ *scriptedAppwireTransport) (any, error) {
			if attempt == 1 {
				// Evidence sends are non-blocking drops: a racing
				// re-entrant dialer (the paced recovery re-reading
				// while the Manager mutation holds its own dial)
				// must never park inside the script past the test
				// body, or cleanup's join of RunSessionTools hangs
				// on a capture the idle path cannot retire.
				select {
				case firstBindAttempt <- struct{}{}:
				default:
				}
				// TRIPWIRE: bound the test-controlled first refusal so a broken test cannot hang.
				select {
				case <-releaseFirstBind:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				return nil, appwire.Unavailable("transient bind refusal")
			}
			select {
			case secondBindAttempt <- struct{}{}:
			default:
			}
			// TRIPWIRE: keep the recovered bind pending until authority checks finish.
			select {
			case <-releaseSecondBind:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			recoveredBindingIDs.Store(binding.BindingID, struct{}{})
			return binding, nil
		},
		onThreadRead: func(appwire.ThreadReadParams, *scriptedAppwireTransport) (appwire.ThreadReadResponse, error) {
			if daemon.bindRequests.Load() >= 2 {
				select {
				case recoveredRead <- struct{}{}:
				default:
				}
			}
			return sessionToolsRelayReadResponse(), nil
		},
		onTurnStart: func(params appwire.TurnStartParams, _ *scriptedAppwireTransport) (any, error) {
			if params.ManagerProof != nil {
				if params.ManagerProof.BindingID == "" {
					return nil, errors.New("recovered Manager mutation had no binding proof")
				}
				if _, ok := recoveredBindingIDs.Load(params.ManagerProof.BindingID); !ok {
					return nil, errors.New("recovered Manager mutation named a binding the daemon never negotiated")
				}
				select {
				case managerTurnBindingID <- params.ManagerProof.BindingID:
				default:
				}
			}
			return appwire.TurnStartResponse{}, nil
		},
	}
	source.dial = daemon.dial

	startSessionToolsOwner(t, source)
	// TRIPWIRE: bound event waits; no sleeps or widened deadlines.
	testwait.Receive(t, "the initial binding attempt", firstBindAttempt)
	close(releaseFirstBind)
	testwait.Receive(t, "the recovery binding attempt", secondBindAttempt)
	ref, err := appwire.ParseRef("local:thread")
	if err != nil {
		t.Fatal(err)
	}
	managerMutation := appwire.TurnStartParams{
		Ref: ref.String(), ThreadID: "instance", ExpectedInstanceID: "instance",
		ClientMutationID: "manager-mutation", Input: []appwire.InputItem{{Type: "text", Text: "manager"}},
		ManagerProof: &appwire.SessionActorProof{CallerRef: "local:manager", Actor: appwire.SessionActor{Kind: "manager"}},
	}
	// Manager input during the recovery window waits for the binding it needs
	// instead of being refused by it: the mutation stays parked while the
	// recovered bind is still gated, then succeeds through it. Failing closed
	// for a target that can never bind stays pinned by the negotiation test.
	managerWaiting := managerMutation
	managerQueued := make(chan error, 1)
	go func() {
		_, err := source.StartTurnAtEntry(t.Context(), entry, managerWaiting)
		managerQueued <- err
	}()
	managerMutation.ManagerProof = nil
	managerMutation.ClientMutationID = "human-mutation"
	if _, err := source.StartTurnAtEntry(t.Context(), entry, managerMutation); err != nil {
		t.Fatalf("human mutation should remain available: %v", err)
	}
	close(releaseSecondBind)
	testwait.Receive(t, "the recovered read", recoveredRead)
	if got := daemon.bindRequests.Load(); got < 2 {
		t.Fatalf("binding attempts = %d, want recovery attempt", got)
	}
	got := testwait.Receive(t, "the recovered Manager mutation", managerTurnBindingID)
	if _, ok := recoveredBindingIDs.Load(got); !ok {
		t.Fatalf("Manager proof binding = %q, which the daemon never recovered", got)
	}
	err = testwait.Receive(t, "the parked Manager mutation", managerQueued)
	if err != nil {
		t.Fatalf("Manager mutation after delayed recovery: %v", err)
	}
}

// TestManagerQueueInputAwaitsDelayedBinding pins Manager input against a
// newly discovered worker whose background RunSessionTools binding is still
// mid-setup: the queue request must establish or await the canonical relay
// binding under its own context instead of being refused outright.
func TestManagerQueueInputAwaitsDelayedBinding(t *testing.T) {
	entry := sessionToolsBindingEntry()
	source := newSessionToolsBindingSource(t, entry)
	bindAttempted := make(chan struct{}, 1)
	releaseBind := make(chan struct{})
	boundBindingID := make(chan string, 1)
	queueProofBindingID := make(chan string, 1)
	daemon := &sessionToolsBindingDaemon{
		features: appwire.FeatureSet{SessionTools: true, TurnStart: true},
		onBind: func(ctx context.Context, _ int, binding appwire.SessionBinding, _ *scriptedAppwireTransport) (any, error) {
			// TRIPWIRE: bound the delayed setup so a broken test cannot hang.
			select {
			case bindAttempted <- struct{}{}:
			default:
			}
			select {
			case <-releaseBind:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			select {
			case boundBindingID <- binding.BindingID:
			default:
			}
			return binding, nil
		},
		onTurnQueue: func(params appwire.TurnQueueParams, _ *scriptedAppwireTransport) (any, error) {
			if params.ManagerProof == nil || params.ManagerProof.BindingID == "" {
				return nil, errors.New("queued Manager input had no binding proof")
			}
			select {
			case queueProofBindingID <- params.ManagerProof.BindingID:
			default:
			}
			return appwire.TurnQueueResponse{}, nil
		},
	}
	source.dial = daemon.dial

	startSessionToolsOwner(t, source)
	// TRIPWIRE: bound event waits; no sleeps or widened deadlines.
	testwait.Receive(t, "the delayed binding attempt", bindAttempted)

	// The Manager queues input while the background binding is still gated
	// mid-setup: the queue must wait for the binding, not be refused by it.
	queued := make(chan error, 1)
	go func() {
		_, err := source.QueueTurn(t.Context(), appwire.TurnQueueParams{
			Ref: "local:thread", ClientMutationID: "manager-queue",
			Input:        []appwire.InputItem{{Type: "text", Text: "queued"}},
			ManagerProof: &appwire.SessionActorProof{CallerRef: "local:manager", Actor: appwire.SessionActor{Kind: "manager"}},
		})
		queued <- err
	}()
	// Barrier, not a timing sleep: today the refusal returns in microseconds
	// while the bind is still gated, so the first branch fires; a queue that
	// awaits the binding instead stays parked and this select falls through
	// to release the gate.
	select {
	case err := <-queued:
		t.Fatalf("Manager queue input refused during delayed binding: %v", err)
	case <-time.After(time.Second):
	}
	close(releaseBind)
	err := testwait.Receive(t, "the queued Manager input", queued)
	if err != nil {
		t.Fatalf("Manager queue input against delayed binding: %v", err)
	}
	publishedBindingID := testwait.Receive(t, "the binding request", boundBindingID)
	got := testwait.Receive(t, "the queued Manager input", queueProofBindingID)
	if got != publishedBindingID {
		t.Fatalf("queued proof binding = %q, published binding = %q", got, publishedBindingID)
	}
	if got := daemon.bindRequests.Load(); got == 0 {
		t.Fatal("delayed binding setup never completed")
	}
}

func TestManagerQueueInputAwaitsStaleBindingRedial(t *testing.T) {
	entry := sessionToolsBindingEntry()
	source := newSessionToolsBindingSource(t, entry)
	// The daemon honors one live session-tools binding: it records the binding
	// each successful bind negotiates and cancels it when the connection that
	// bound it dies, exactly like the real daemon's per-connection binding.
	var liveBinding atomic.Value
	liveBinding.Store("")
	relayConns := make(chan *scriptedAppwireTransport, 4)
	secondBindAttempted := make(chan struct{}, 1)
	releaseSecondBind := make(chan struct{})
	firstBindingID := make(chan string, 1)
	queueProofBindingID := make(chan string, 1)
	var daemon *sessionToolsBindingDaemon
	daemon = &sessionToolsBindingDaemon{
		features: appwire.FeatureSet{SessionTools: true, TurnStart: true},
		onBind: func(ctx context.Context, attempt int, binding appwire.SessionBinding, transport *scriptedAppwireTransport) (any, error) {
			if attempt >= 2 {
				// TRIPWIRE: bound the delayed re-dial so a broken test cannot hang.
				select {
				case secondBindAttempted <- struct{}{}:
				default:
				}
				select {
				case <-releaseSecondBind:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			liveBinding.Store(binding.BindingID)
			select {
			case relayConns <- transport:
			default:
			}
			if daemon.bindRequests.Load() == 1 {
				select {
				case firstBindingID <- binding.BindingID:
				default:
				}
			}
			return binding, nil
		},
		onTurnQueue: func(params appwire.TurnQueueParams, _ *scriptedAppwireTransport) (any, error) {
			if params.ManagerProof == nil || params.ManagerProof.BindingID == "" {
				return nil, errors.New("queued Manager input had no binding proof")
			}
			if got := params.ManagerProof.BindingID; got != liveBinding.Load().(string) {
				return nil, errors.New("daemon refused canceled binding " + got)
			}
			select {
			case queueProofBindingID <- params.ManagerProof.BindingID:
			default:
			}
			return appwire.TurnQueueResponse{}, nil
		},
	}
	source.dial = daemon.dial

	startSessionToolsOwner(t, source)
	// TRIPWIRE: bound event waits; no sleeps or widened deadlines.
	originalBindingID := testwait.Receive(t, "the first binding", firstBindingID)
	firstConn := testwait.Receive(t, "the first relay connection", relayConns)
	// The relay's read loop observes a closed transport asynchronously, and
	// the dialer publishes its entry before the connection is even installed,
	// so "serving state unknown" alone cannot distinguish a registered
	// disconnection from a dial that has not finished. Wait for the first
	// connection to be live first, so that after the close, unknown can only
	// mean the disconnection was actually observed.
	ref, err := appwire.ParseRef("local:thread")
	if err != nil {
		t.Fatal(err)
	}
	testwait.Until(t, "the first relay connection to become live", func() bool {
		_, known := source.SessionToolsSupported(ref)
		return known
	})

	// The relay's daemon connection drops. The daemon cancels the binding it
	// carried; the map still holds the old binding until the re-dial replaces
	// it, and that re-dial is gated mid-negotiation.
	liveBinding.Store("")
	firstConn.Close()
	// The relay's read loop observes the closed transport asynchronously, so
	// a closing race exists before the hub has learned the connection died.
	// Wait for the disconnection to register on the session before queuing:
	// the scenario under test is input arriving once reconnection is
	// pending, and the ref's serving state is the observable for that.
	testwait.Until(t, "the relay to register the disconnection", func() bool {
		_, known := source.SessionToolsSupported(ref)
		return !known
	})

	// The Manager queues input while reconnection is pending: the queue must
	// await the replacement binding, not send the canceled one.
	queued := make(chan error, 1)
	go func() {
		_, err := source.QueueTurn(t.Context(), appwire.TurnQueueParams{
			Ref: "local:thread", ClientMutationID: "manager-queue",
			Input:        []appwire.InputItem{{Type: "text", Text: "queued"}},
			ManagerProof: &appwire.SessionActorProof{CallerRef: "local:manager", Actor: appwire.SessionActor{Kind: "manager"}},
		})
		queued <- err
	}()
	// Barrier, not a timing sleep: today the canceled binding is refused in
	// microseconds while the re-dial is still gated, so the first branch
	// fires; a queue that awaits the re-dial stays parked and this select
	// falls through to release the gate.
	select {
	case err := <-queued:
		t.Fatalf("Manager queue input refused over canceled binding: %v", err)
	case <-time.After(time.Second):
	}
	close(releaseSecondBind)
	err = testwait.Receive(t, "the queued Manager input", queued)
	if err != nil {
		t.Fatalf("Manager queue input after relay re-dial: %v", err)
	}
	got := testwait.Receive(t, "the queued Manager input", queueProofBindingID)
	if got == originalBindingID {
		t.Fatal("queued input rode the binding canceled with the dead relay connection")
	}
	if got != liveBinding.Load().(string) {
		t.Fatalf("queued proof binding = %q, live binding = %q", got, liveBinding.Load().(string))
	}
	if got := daemon.bindRequests.Load(); got < 2 {
		t.Fatalf("relay re-dial bindings = %d, want at least 2", got)
	}
	source.sessionToolsMu.Lock()
	published := source.sessionToolsConnections["local:thread"].binding.BindingID
	source.sessionToolsMu.Unlock()
	if published == originalBindingID {
		t.Fatal("stale binding still published after the relay re-dial")
	}
}

// TestSessionToolsRetainedRelayRetriesFirstDialFailure pins the retained
// relay's recovery when the connection that serves it never arrives. Recovery
// resumes the target a read demanded, and a read whose connection failed has
// none of its own: it must still leave recovery that target, or the retained
// relay plans nothing, never redials, and the binding is never renegotiated.
func TestSessionToolsRetainedRelayRetriesFirstDialFailure(t *testing.T) {
	entry := sessionToolsBindingEntry()
	source := newSessionToolsBindingSource(t, entry)
	var dials atomic.Int32
	recoveredBind := make(chan struct{}, 1)
	recoveredRead := make(chan struct{}, 1)
	daemon := &sessionToolsBindingDaemon{
		features: appwire.FeatureSet{SessionTools: true},
		onBind: func(_ context.Context, _ int, binding appwire.SessionBinding, _ *scriptedAppwireTransport) (any, error) {
			select {
			case recoveredBind <- struct{}{}:
			default:
			}
			return binding, nil
		},
		onThreadRead: func(appwire.ThreadReadParams, *scriptedAppwireTransport) (appwire.ThreadReadResponse, error) {
			select {
			case recoveredRead <- struct{}{}:
			default:
			}
			return sessionToolsRelayReadResponse(), nil
		},
	}
	source.dial = func(ctx context.Context, endpoint string, client *http.Client, header http.Header) (appwire.Transport, error) {
		if dials.Add(1) == 1 {
			return nil, appwire.Unavailable("transient dial failure")
		}
		return daemon.dial(ctx, endpoint, client, header)
	}

	startSessionToolsOwner(t, source)
	// TRIPWIRE: bound event waits; no sleeps or widened deadlines.
	testwait.Receive(t, "the recovery binding attempt", recoveredBind)
	testwait.Receive(t, "the recovery read", recoveredRead)
	if got := dials.Load(); got < 2 {
		t.Fatalf("dial attempts = %d, want the failed dial and its recovery", got)
	}
}
