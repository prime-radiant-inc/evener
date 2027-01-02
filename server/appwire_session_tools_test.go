package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func TestSessionToolsRealConnectionBinding(t *testing.T) {
	t.Parallel()
	session := newNotesTestSession(t)
	srv := newIdentifiedTestServer(t, "local", session.ID())
	srv.SetSessionTools(func() *agent.Session { return session })
	client := dialServerAppWire(t, srv)
	binding := appwire.SessionBinding{Ref: "local:" + session.ID(), InstanceID: session.ID(), HubID: "hub-test", BindingID: "connection-test"}
	var bound appwire.SessionBinding
	forged := binding
	forged.InstanceID = "another-instance"
	if err := client.Request(context.Background(), appwire.MethodRuntimeSessionBind, forged, &bound); err == nil {
		t.Fatal("forged runtime identity accepted")
	}
	if err := client.Request(context.Background(), appwire.MethodRuntimeSessionBind, binding, &bound); err != nil {
		t.Fatalf("bind discovered live runtime over real connection: %v", err)
	}
	if bound != binding {
		t.Fatalf("binding = %+v, want %+v", bound, binding)
	}
	if err := client.Request(context.Background(), appwire.MethodRuntimeSessionBind, binding, &bound); err == nil {
		t.Fatal("duplicate connection binding accepted")
	}
}

// SetHubClient must only ever publish a registry that already holds the
// binding that selected it. A Manager tool woken by the publish otherwise
// finds an empty registry and refuses the operation the binding was meant to
// enable.
func TestSessionToolsPublishesRegistryWithFirstBinding(t *testing.T) {
	t.Parallel()
	session := newNotesTestSession(t)
	srv := newIdentifiedTestServer(t, "local", session.ID())
	srv.SetSessionTools(func() *agent.Session { return session })
	published := make(chan int, 1)
	srv.SetTestOnlySessionToolsPublished(func(registry *runtimeHubClients) {
		// The caller holds the registry lock; the test reads the count it
		// observes at the publish point.
		published <- len(registry.clients)
	})
	client := dialServerAppWire(t, srv)
	binding := appwire.SessionBinding{Ref: "local:" + session.ID(), InstanceID: session.ID(), HubID: "hub-order", BindingID: "order-test"}
	var bound appwire.SessionBinding
	if err := client.Request(t.Context(), appwire.MethodRuntimeSessionBind, binding, &bound); err != nil {
		t.Fatalf("bind: %v", err)
	}
	select {
	case got := <-published:
		if got != 1 {
			t.Fatalf("registry published with %d clients, want the first binding in place", got)
		}
	default:
		t.Fatal("no registry was published for the first binding")
	}
}

func TestSessionToolsLiveBindingCannotBeDisplaced(t *testing.T) {
	model := &bindingProbeAdapter{}
	modelClient := llm.NewClient()
	modelClient.Register(model)
	dir := t.TempDir()
	session, err := agent.NewSession(modelClient, provider.NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), agent.SessionConfig{StateDir: dir, Manager: true, ProjectManager: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(session.Close)
	srv := NewServer(ServerConfig{HubToken: testServerHubToken})
	setAppIdentity(t, srv, "local", session.ID())
	srv.SetSessionTools(func() *agent.Session { return session })
	var registry atomic.Pointer[runtimeHubClients]
	srv.SetTestOnlySessionToolsPublished(registry.Store)
	httpServer := httptest.NewServer(srv)
	t.Cleanup(httpServer.Close)
	binding := appwire.SessionBinding{Ref: "local:" + session.ID(), InstanceID: session.ID(), HubID: "hub-a", BindingID: "first"}
	claimed := binding
	claimed.BindingID = "second"
	firstOwner := &bindingProbeOwner{}
	secondOwner := &bindingProbeOwner{}
	dial := func(binding appwire.SessionBinding, owner appwire.SessionHubClient) *appwire.Client {
		t.Helper()
		transport, err := appwire.DialWebSocketWithHeaders(t.Context(), "ws"+httpServer.URL[len("http"):]+"/rpc", httpServer.Client(), serverTestAuthHeader(testServerHubToken))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = transport.Close() })
		client := appwire.NewClient(transport)
		client.SetSessionTools(binding, owner)
		client.Start(t.Context())
		if _, err := client.Initialize(t.Context(), appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}); err != nil {
			t.Fatal(err)
		}
		return client
	}
	first := dial(binding, firstOwner)
	second := dial(claimed, secondOwner)
	if err := first.BindSessionTools(t.Context()); err != nil {
		t.Fatalf("first bind: %v", err)
	}
	if registry.Load() == nil {
		t.Fatal("first binding published no Manager registry")
	}
	if view, err := registry.Load().State(t.Context()); err != nil || !view.Manager || !view.ProjectManager {
		t.Fatalf("bound Manager state = %+v, %v", view, err)
	}
	if err := second.BindSessionTools(t.Context()); err == nil {
		t.Fatal("second client displaced a live binding")
	} else {
		var wire appwire.WireError
		if !errors.As(err, &wire) || wire.Code != appwire.CodeConflict {
			t.Fatalf("second bind = %v, want conflict", err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if _, err := session.ProcessInput(ctx, "use Manager discovery", nil); err != nil {
		t.Fatalf("original binding no longer serves Manager request: %v", err)
	}
	if firstOwner.invokes.Load() != 1 {
		t.Fatalf("original socket Invoke count = %d, model calls = %d, tool calls = %d", firstOwner.invokes.Load(), model.calls.Load(), model.toolCalls.Load())
	}
	if secondOwner.states.Load() != 0 || secondOwner.invokes.Load() != 0 {
		t.Fatalf("rejected socket served State/Invoke: %d/%d", secondOwner.states.Load(), secondOwner.invokes.Load())
	}
	if err := first.Close(); err != nil {
		t.Fatalf("close first socket: %v", err)
	}
	// A closed socket is the legitimate reconnect case. Its old binding must
	// not permanently reserve the hub ID.
	deadline := time.After(5 * time.Second)
	for {
		err := second.BindSessionTools(t.Context())
		if err == nil {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("reconnect never replaced closed socket: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

type bindingProbeOwner struct {
	states  atomic.Int32
	invokes atomic.Int32
}

func (o *bindingProbeOwner) State(context.Context) (appwire.ManagerView, error) {
	o.states.Add(1)
	return appwire.ManagerView{Manager: true}, nil
}
func (o *bindingProbeOwner) Invoke(context.Context, appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	o.invokes.Add(1)
	return appwire.SessionOperationResponse{Discover: &appwire.SessionDiscovery{}}, nil
}
func (*bindingProbeOwner) Watch(context.Context, appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	return nil, errors.New("watch not expected")
}

type bindingProbeAdapter struct {
	calls     atomic.Int32
	toolCalls atomic.Int32
}

func (*bindingProbeAdapter) Name() string { return "openai" }
func (*bindingProbeAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}
func (a *bindingProbeAdapter) Complete(_ context.Context, request llm.Request) (llm.Response, error) {
	a.calls.Add(1)
	if len(request.Tools) == 0 {
		return llm.Response{Provider: a.Name(), Model: request.Model, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "test session"}}}}, nil
	}
	name, args := "job_list", json.RawMessage(`{"hub":{"mode":"discovery"}}`)
	if a.toolCalls.Add(1) > 1 {
		name, args = "communicate", json.RawMessage(`{"content":"done","next":"send_and_end_turn"}`)
	}
	call := llm.ToolCallData{ID: name, Name: name, Arguments: args, Type: "function"}
	return llm.Response{Provider: a.Name(), Model: request.Model, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &call}}}}, nil
}

type authorityState struct{ view appwire.ManagerView }

func (s *authorityState) State(context.Context) (appwire.ManagerView, error) { return s.view, nil }
func (*authorityState) Invoke(context.Context, appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	return appwire.SessionOperationResponse{}, nil
}
func (*authorityState) Watch(ctx context.Context, _ appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	out := make(chan appwire.SessionWatchUpdate)
	go func() { <-ctx.Done(); close(out) }()
	return out, nil
}

func newSessionAuthorities(t *testing.T) (*agent.Session, *runtimeHubClients) {
	t.Helper()
	session := newNotesTestSession(t)
	clients := &runtimeHubClients{clients: map[string]*runtimeHubClient{}}
	for _, hub := range []string{"hub-a", "hub-b"} {
		life, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		clients.clients[hub] = &runtimeHubClient{
			current: func() *agent.Session { return session },
			session: session,
			binding: appwire.SessionBinding{InstanceID: session.ID(), HubID: hub},
			client:  &authorityState{},
			ctx:     life,
			cancel:  cancel,
		}
	}
	return session, clients
}

func TestSessionToolsAuthoritySelection(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, clients := newSessionAuthorities(t)
	// Two simultaneous live bindings fail closed: nothing picks an order.
	if _, err := clients.admitted(t.Context()); err == nil {
		t.Fatal("simultaneous live bindings selected by connection order")
	}
	// One live binding is selected by liveness alone, not by any hub setting.
	clients.clients["hub-b"].cancel()
	updates, err := clients.Watch(t.Context(), appwire.SessionWatchRequest{})
	if err != nil {
		t.Fatal(err)
	}
	// The selection is sticky: a disconnected authority never falls back to
	// another hub, and a later operation still names the dead selection.
	clients.clients["hub-a"].cancel()
	if _, err := clients.admitted(t.Context()); err == nil {
		t.Fatal("disconnected authority silently switched hubs")
	}
	select {
	case _, ok := <-updates:
		if ok {
			t.Fatal("replaced binding delivered observation")
		}
	case <-ctx.Done():
		t.Fatal("replaced binding did not cancel observation")
	}
}

func TestSessionToolsConflictingEnabledHubAfterSelection(t *testing.T) {
	session, clients := newSessionAuthorities(t)
	// One live binding selects.
	stateB := clients.clients["hub-b"].client
	clients.clients["hub-b"].cancel()
	if _, err := clients.admitted(t.Context()); err != nil {
		t.Fatalf("first selection: %v", err)
	}
	// A second simultaneous live binding after selection conflicts on every
	// operation rather than displacing or reordering the selection.
	lifeB, cancelB := context.WithCancel(t.Context())
	defer cancelB()
	clients.clients["hub-b"] = &runtimeHubClient{current: func() *agent.Session { return session }, session: session, binding: appwire.SessionBinding{InstanceID: session.ID(), HubID: "hub-b"}, client: stateB, ctx: lifeB, cancel: cancelB}
	assertConflict := func(operation string, err error) {
		t.Helper()
		var wire appwire.WireError
		if !errors.As(err, &wire) || wire.Code != appwire.CodeConflict {
			t.Fatalf("%s with a second live binding = %v, want authority conflict", operation, err)
		}
	}
	_, err := clients.Invoke(t.Context(), appwire.SessionOperationRequest{Discover: &appwire.ThreadListParams{}})
	assertConflict("Invoke", err)
}

func TestSessionToolsActorResolverStaysWithRuntimeRegistry(t *testing.T) {
	first := newNotesTestSession(t)
	current := first
	s := NewServer(ServerConfig{})
	defer s.Close()
	ref := "local:" + first.ID()
	prepareIdentity := func(session *agent.Session) {
		t.Helper()
		prepared, err := PrepareAppIdentityForRef("local", session.ID(), ref, "")
		if err != nil {
			t.Fatal(err)
		}
		s.ReplaceAppIdentity(prepared, nil)
	}
	prepareIdentity(first)
	s.SetSessionTools(func() *agent.Session { return current })
	client := dialServerAppWire(t, s)

	bind := func(session *agent.Session, hubID, bindingID string) {
		t.Helper()
		binding := appwire.SessionBinding{
			Ref:        ref,
			InstanceID: session.ID(),
			HubID:      hubID,
			BindingID:  bindingID,
		}
		var bound appwire.SessionBinding
		if err := client.Request(t.Context(), appwire.MethodRuntimeSessionBind, binding, &bound); err != nil {
			t.Fatal(err)
		}
	}
	resolver := func() func(appwire.SessionActorProof) (schema.SessionActor, error) {
		t.Helper()
		s.mu.RLock()
		defer s.mu.RUnlock()
		return s.resolveManagerActor
	}
	proof := func(bindingID string) appwire.SessionActorProof {
		return appwire.SessionActorProof{BindingID: bindingID, CallerRef: "local:manager-origin", Actor: appwire.SessionActor{Kind: "manager"}}
	}
	bind(first, "first-hub", "first-binding")
	oldResolver := resolver()
	if _, err := oldResolver(proof("first-binding")); err != nil {
		t.Fatalf("first resolver rejected its binding: %v", err)
	}

	second := newNotesTestSession(t)
	current = second
	prepareIdentity(second)
	client = dialServerAppWire(t, s)
	bind(second, "second-hub", "second-binding")
	currentResolver := resolver()
	if _, err := oldResolver(proof("second-binding")); err == nil {
		t.Fatal("old resolver accepted replacement runtime binding")
	}
	if _, err := currentResolver(proof("second-binding")); err != nil {
		t.Fatalf("current resolver rejected replacement binding: %v", err)
	}
	if _, err := currentResolver(proof("first-binding")); err == nil {
		t.Fatal("current resolver accepted stale binding proof")
	}
}

func TestSessionToolsSelectedHubDoesNotFallBackAfterDisconnect(t *testing.T) {
	t.Parallel()
	session := newNotesTestSession(t)
	clients := &runtimeHubClients{clients: make(map[string]*runtimeHubClient)}
	owners := map[string]*selectionProbeOwner{"hub-a": {}, "hub-b": {}}
	install := func(hub string) context.CancelFunc {
		life, cancel := context.WithCancel(t.Context())
		clients.clients[hub] = &runtimeHubClient{
			current: func() *agent.Session { return session },
			session: session,
			binding: appwire.SessionBinding{Ref: "local:" + session.ID(), InstanceID: session.ID(), HubID: hub},
			client:  owners[hub],
			ctx:     life,
			cancel:  cancel,
		}
		return cancel
	}

	cancelA := install("hub-a")
	cancelB := install("hub-b")
	cancelB()
	request := appwire.SessionOperationRequest{Discover: &appwire.ThreadListParams{}}
	if _, err := clients.Invoke(t.Context(), request); err != nil {
		t.Fatalf("initial invocation through A: %v", err)
	}
	if owners["hub-a"].invokes != 1 || owners["hub-b"].invokes != 0 {
		t.Fatalf("initial invocation counts A/B = %d/%d", owners["hub-a"].invokes, owners["hub-b"].invokes)
	}

	cancelB = install("hub-b")
	defer cancelB()
	cancelA()
	if _, err := clients.Invoke(t.Context(), request); err == nil {
		t.Fatal("invocation succeeded after selected A disconnected")
	}
	if _, err := clients.State(t.Context()); err == nil {
		t.Fatal("state read succeeded after selected A disconnected")
	}
	if _, err := clients.Watch(t.Context(), appwire.SessionWatchRequest{}); err == nil {
		t.Fatal("watch succeeded after selected A disconnected")
	}
	if b := owners["hub-b"]; b.states != 0 || b.invokes != 0 || b.watches != 0 {
		t.Fatalf("disconnected selected A fell back to B, B calls state/invoke/watch = %d/%d/%d", b.states, b.invokes, b.watches)
	}

	// Rebinding A restores service even when B is no longer live.
	cancelB()
	install("hub-a")
	if _, err := clients.Invoke(t.Context(), request); err != nil {
		t.Fatalf("invocation after A reconnected: %v", err)
	}
	if owners["hub-a"].invokes != 2 || owners["hub-b"].invokes != 0 {
		t.Fatalf("post-reconnect invocation counts A/B = %d/%d", owners["hub-a"].invokes, owners["hub-b"].invokes)
	}

	// Two live owners remain a conflict, including after A has been selected.
	cancelB = install("hub-b")
	defer cancelB()
	if _, err := clients.admitted(t.Context()); err == nil {
		t.Fatal("simultaneous live A and B bindings were admitted")
	} else {
		var wire appwire.WireError
		if !errors.As(err, &wire) || wire.Code != appwire.CodeConflict {
			t.Fatalf("simultaneous live bindings error = %v, want conflict", err)
		}
	}
}

type selectionProbeOwner struct {
	states  int
	invokes int
	watches int
}

func (o *selectionProbeOwner) State(context.Context) (appwire.ManagerView, error) {
	o.states++
	return appwire.ManagerView{Manager: true}, nil
}
func (o *selectionProbeOwner) Invoke(context.Context, appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	o.invokes++
	return appwire.SessionOperationResponse{Discover: &appwire.SessionDiscovery{}}, nil
}
func (o *selectionProbeOwner) Watch(context.Context, appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	o.watches++
	return nil, nil
}
