package server

import (
	"context"
	"sync"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// SetSessionTools connects the fixed transport to the live runtime getter. Clear
// replaces the runtime, so neither the getter nor the binding is a launch option.
func (s *Server) SetSessionTools(current func() *agent.Session) {
	var mu sync.Mutex
	var selectedSession *agent.Session
	var clients *runtimeHubClients
	s.AppServer().InstallSessionTools(func(ctx context.Context, binding appwire.SessionBinding, client appwire.SessionHubClient) error {
		session := current()
		if session == nil {
			return appwire.Unavailable("runtime unavailable")
		}
		s.mu.RLock()
		expectedRef, threadID := s.appRef, s.appThreadID
		publishedHook := s.testOnlySessionToolsPublished
		s.mu.RUnlock()
		if expectedRef == "" || threadID != session.ID() || binding.Ref != expectedRef || binding.InstanceID != session.ID() {
			return appwire.InvalidRequest("binding does not name this live runtime")
		}
		mu.Lock()
		defer mu.Unlock()
		freshSelection := selectedSession != session
		var registry *runtimeHubClients
		if freshSelection {
			if clients != nil {
				clients.close()
			}
			selectedSession = session
			clients = &runtimeHubClients{clients: map[string]*runtimeHubClient{}}
			registry = clients
			s.mu.Lock()
			s.resolveManagerActor = func(proof appwire.SessionActorProof) (schema.SessionActor, error) {
				registry.mu.Lock()
				defer registry.mu.Unlock()
				caller, err := appwire.ParseRef(proof.CallerRef)
				if err != nil || caller.String() != proof.CallerRef || proof.BindingID == "" || proof.Actor.ManagerRef != "" || proof.Actor.AgentRef != "" {
					return schema.SessionActor{}, appwire.InvalidRequest("actor is not authenticated by the live binding")
				}
				for _, client := range registry.clients {
					if client.binding.BindingID == proof.BindingID && client.valid() == nil && client.binding.Ref != proof.CallerRef {
						switch {
						case proof.Actor.Kind == "peer" && proof.Actor.AgentSessionID == "":
							return schema.SessionActor{Kind: "peer"}, nil
						case proof.Actor.Kind == "manager" && proof.Actor.AgentSessionID == "":
							return schema.SessionActor{Kind: "manager", ManagerRef: proof.CallerRef, ProjectManager: proof.Actor.ProjectManager}, nil
						case proof.Actor.Kind == "agent" && appwire.ValidRefPart(proof.Actor.AgentSessionID):
							return schema.SessionActor{Kind: "agent", AgentRef: proof.CallerRef, AgentSessionID: proof.Actor.AgentSessionID}, nil
						}
					}
				}
				return schema.SessionActor{}, appwire.InvalidRequest("actor is not authenticated by the live binding")
			}
			s.mu.Unlock()
		}
		lifetime, cancel := context.WithCancel(ctx)
		clients.mu.Lock()
		defer clients.mu.Unlock()
		if previous := clients.clients[binding.HubID]; previous != nil {
			if previous.ctx.Err() == nil {
				cancel()
				return appwire.Conflict("hub already has a live runtime binding")
			}
			previous.cancel()
		} else if len(clients.clients) >= appwire.SessionToolsPendingLimit {
			cancel()
			return appwire.Unavailable("runtime hub binding limit reached")
		}
		clients.clients[binding.HubID] = &runtimeHubClient{current: current, session: session, binding: binding, client: client, ctx: lifetime, cancel: cancel}
		if freshSelection {
			// Publish only once the first binding is in place. A Manager tool
			// woken by SetHubClient must find a registry it can use; an empty
			// registry would refuse the operation in the window between the
			// publish and the insert.
			if publishedHook != nil {
				publishedHook(registry)
			}
			session.SetHubClient(registry)
		}
		session.HubBindingChanged()
		return nil
	})
}

// SetTestOnlySessionToolsPublished installs an observer on a freshly selected
// runtime registry, called with the registry's lock held immediately before
// the registry is published to the session. It exists for the installation
// ordering regression: publishing before the first binding is inserted strands
// a Manager tool woken by SetHubClient.
func (s *Server) SetTestOnlySessionToolsPublished(fn func(*runtimeHubClients)) {
	s.mu.Lock()
	s.testOnlySessionToolsPublished = fn
	s.mu.Unlock()
}

// Selection follows the live binding, not a hub-side setting: a session
// started as a Manager carries its own authority. Once selected, disconnect
// never falls back to another hub. Simultaneous live bindings from distinct
// hubs fail closed instead of picking an order.
type runtimeHubClients struct {
	mu       sync.Mutex
	clients  map[string]*runtimeHubClient
	selected string
}

func (c *runtimeHubClients) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, client := range c.clients {
		client.cancel()
	}
}

// State answers from the session itself, not from any hub preference: the
// session's start-time Manager property is the whole truth, reported through
// the wire shape hub-side admission reads.
func (c *runtimeHubClients) State(ctx context.Context) (appwire.ManagerView, error) {
	client, err := c.admitted(ctx)
	if err != nil {
		return appwire.ManagerView{}, err
	}
	view := appwire.ManagerView{Ref: client.binding.Ref, InstanceID: client.binding.InstanceID}
	if client.session != nil {
		meta := client.session.Meta()
		view.Manager, view.ProjectManager = meta.Manager, meta.ProjectManager
	}
	return view, nil
}

// admitted returns the hub client operations run through. A Manager session is
// admitted because it was started as one; nothing here reads hub state. Two
// simultaneous live bindings fail closed rather than picking an order, even
// after one was already selected: a second hub installing a live binding means
// two hubs each believe they own this session.
func (c *runtimeHubClients) admitted(ctx context.Context) (*runtimeHubClient, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var live []*runtimeHubClient
	if c.selected != "" {
		client := c.clients[c.selected]
		if client == nil || client.valid() != nil {
			return nil, appwire.Unavailable("selected runtime hub binding is not live")
		}
		live = append(live, client)
	}
	for hub, client := range c.clients {
		if hub == c.selected || client.valid() != nil {
			continue
		}
		live = append(live, client)
	}
	switch {
	case len(live) == 1:
		c.selected = live[0].binding.HubID
		return live[0], nil
	case len(live) == 0:
		return nil, appwire.Unavailable("runtime hub binding is not live")
	default:
		return nil, appwire.Conflict("multiple hubs hold live runtime bindings")
	}
}
func (c *runtimeHubClients) Invoke(ctx context.Context, p appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	client, err := c.admitted(ctx)
	if err != nil {
		return appwire.SessionOperationResponse{}, err
	}
	return client.Invoke(ctx, p)
}
func (c *runtimeHubClients) Watch(ctx context.Context, p appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	client, err := c.admitted(ctx)
	if err != nil {
		return nil, err
	}
	return client.Watch(ctx, p)
}

type runtimeHubClient struct {
	current func() *agent.Session
	session *agent.Session
	binding appwire.SessionBinding
	client  appwire.SessionHubClient
	ctx     context.Context
	cancel  context.CancelFunc
}

type sessionActorContextKey struct{}

// withSessionActor marks an internally authenticated input request. Incoming
// AppWire requests cannot set this key; hub-to-runtime requests use a proof.
func withSessionActor(ctx context.Context, actor schema.SessionActor) context.Context {
	return context.WithValue(ctx, sessionActorContextKey{}, actor)
}

// A starter can supply the initial task without gaining Manager input rights.
func (s *Server) startActor(ctx context.Context, proof *appwire.SessionActorProof) (schema.SessionActor, bool, error) {
	if proof != nil && proof.Actor.Kind == "agent" {
		actor, err := s.provenActor(*proof, "agent")
		return actor, err == nil, err
	}
	return s.inputActor(ctx, proof)
}

func (s *Server) inputActor(ctx context.Context, proof *appwire.SessionActorProof) (schema.SessionActor, bool, error) {
	if proof != nil {
		actor, err := s.provenActor(*proof, "manager")
		return actor, err == nil, err
	}
	if actor, ok := ctx.Value(sessionActorContextKey{}).(schema.SessionActor); ok {
		if actor.Kind != "manager" || actor.ManagerRef == "" {
			return schema.SessionActor{}, false, appwire.InvalidRequest("invalid internal Manager actor")
		}
		return actor, true, nil
	}
	return schema.SessionActor{Kind: "human"}, false, nil
}

// provenActor resolves a hub's proof over its live binding, refusing a proof of
// any other kind: a peer may leave a message but never give Manager input.
func (s *Server) provenActor(proof appwire.SessionActorProof, kind string) (schema.SessionActor, error) {
	s.mu.RLock()
	resolve := s.resolveManagerActor
	s.mu.RUnlock()
	if resolve == nil {
		return schema.SessionActor{}, appwire.InvalidRequest("session input has no live binding")
	}
	if proof.Actor.Kind != kind {
		return schema.SessionActor{}, appwire.InvalidRequest("actor may not give this input")
	}
	return resolve(proof)
}

// handleAppSessionMessage accepts a message the hub delivers for another
// session.
func (s *Server) handleAppSessionMessage(_ context.Context, params appwire.SessionMessageDeliverParams) (appwire.SessionMessageResponse, error) {
	if params.Proof == nil {
		return appwire.SessionMessageResponse{}, appwire.InvalidRequest("a session message needs a proven sender")
	}
	if _, err := s.provenActor(*params.Proof, "peer"); err != nil {
		return appwire.SessionMessageResponse{}, err
	}
	unlock, err := s.admitRetrySafeMutation(params.Ref, "", &params.ExpectedInstanceID, &params.ClientMutationID)
	if err != nil {
		return appwire.SessionMessageResponse{}, err
	}
	defer unlock()
	s.mu.RLock()
	fn := s.sessionMessageFunc
	s.mu.RUnlock()
	if fn == nil {
		return appwire.SessionMessageResponse{}, appwire.Unavailable("session messages not available")
	}
	delivery, err := fn(agent.PeerMessage{
		ID: params.ClientMutationID, FromRef: params.Proof.CallerRef, FromName: params.FromName,
		FromProject: params.FromProject, FromHub: params.FromHub, Text: params.Text, Provenance: params.Provenance,
	})
	if err != nil {
		return appwire.SessionMessageResponse{}, agent.NormalizeClientMutationError(params.ClientMutationID, err)
	}
	return appwire.SessionMessageResponse{Delivery: delivery, MessageID: params.ClientMutationID}, nil
}

func (c *runtimeHubClient) valid() error {
	if c.ctx.Err() != nil || c.current() != c.session || c.session.ID() != c.binding.InstanceID {
		return appwire.Unavailable("runtime binding replaced or disconnected")
	}
	return nil
}
func (c *runtimeHubClient) State(ctx context.Context) (appwire.ManagerView, error) {
	if err := c.valid(); err != nil {
		return appwire.ManagerView{}, err
	}
	ctx, cancel := c.callContext(ctx)
	defer cancel()
	return c.client.State(ctx)
}
func (c *runtimeHubClient) Invoke(ctx context.Context, request appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	if err := c.valid(); err != nil {
		return appwire.SessionOperationResponse{}, err
	}
	ctx, cancel := c.callContext(ctx)
	defer cancel()
	return c.client.Invoke(ctx, request)
}
func (c *runtimeHubClient) Watch(ctx context.Context, request appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	if err := c.valid(); err != nil {
		return nil, err
	}
	ctx, cancel := c.callContext(ctx)
	updates, err := c.client.Watch(ctx, request)
	if err != nil {
		cancel()
		return nil, err
	}
	out := make(chan appwire.SessionWatchUpdate)
	go func() {
		defer cancel()
		defer close(out)
		for {
			select {
			case <-ctx.Done():
				return
			case update, ok := <-updates:
				if !ok {
					return
				}
				select {
				case out <- update:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return out, nil
}

func (c *runtimeHubClient) callContext(ctx context.Context) (context.Context, context.CancelFunc) {
	call, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(c.ctx, cancel)
	return call, func() { stop(); cancel() }
}
