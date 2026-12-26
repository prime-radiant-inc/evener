package hub

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appserver"
)

// newRelayTestServer serves a hub app server over the given source on a
// fresh httptest WebSocket server, closed at test end.
func newRelayTestServer(t *testing.T, source appsource.Source) *httptest.Server {
	t.Helper()
	hub, _ := newRelayTestServerWithApp(t, source)
	return hub
}

func newRelayTestServerWithApp(t *testing.T, source appsource.Source) (*httptest.Server, *appserver.Server) {
	t.Helper()
	sources := appsource.NewRegistry()
	sources.Add(source)
	appServer := newHubAppServer(testWebConfig(t, hubcore.WebConfig{}), sources)
	hub := httptest.NewServer(http.HandlerFunc(appServer.ServeWebSocket))
	t.Cleanup(hub.Close)
	return hub, appServer
}

type relaySessionTestSource struct {
	relayLifecycleSource
	id    string
	lease *scriptedRelaySessionLease

	mu              sync.Mutex
	acquireCalls    int
	legacyReadCalls int
	legacySubCalls  int
	startTurnCalls  int
	resolveRelay    func(appwire.ThreadReadParams) (appwire.Ref, error)
	acquireRelay    func(appwire.Ref) (appsource.RelaySessionRoutePublicationLease, error)
}

func (s *relaySessionTestSource) ID() string {
	if s.id != "" {
		return s.id
	}
	return "local"
}

func (s *relaySessionTestSource) ReadThread(context.Context, appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
	s.mu.Lock()
	s.legacyReadCalls++
	s.mu.Unlock()
	return appwire.ThreadReadResponse{}, errors.New("legacy ReadThread must not be used for an atomic LocalDaemon rejoin")
}

func (s *relaySessionTestSource) SubscribeThread(context.Context, appwire.ThreadReadParams) (<-chan appwire.Notification, error) {
	s.mu.Lock()
	s.legacySubCalls++
	s.mu.Unlock()
	return nil, errors.New("legacy SubscribeThread must not be used for a LocalDaemon relay")
}

func (s *relaySessionTestSource) StartTurn(context.Context, appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
	s.mu.Lock()
	s.startTurnCalls++
	s.mu.Unlock()
	return appwire.TurnStartResponse{Turn: appwire.Turn{ID: "turn-started"}}, nil
}

func (s *relaySessionTestSource) ResolveRelaySession(params appwire.ThreadReadParams) (appwire.Ref, error) {
	if s.resolveRelay != nil {
		return s.resolveRelay(params)
	}
	if params.Ref != "" {
		return appwire.ParseRef(params.Ref)
	}
	if params.ThreadID == "" {
		return appwire.Ref{}, errors.New("missing relay target")
	}
	return appwire.Ref{SourceID: s.ID(), ThreadID: params.ThreadID}, nil
}

func (s *relaySessionTestSource) AcquireRelaySession(ref appwire.Ref) (appsource.RelaySessionRoutePublicationLease, error) {
	s.mu.Lock()
	s.acquireCalls++
	s.mu.Unlock()
	if s.acquireRelay != nil {
		return s.acquireRelay(ref)
	}
	if s.lease == nil {
		return nil, nil
	}
	return routeAwareTestLease(s.lease), nil
}

func (s *relaySessionTestSource) acquireCallCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.acquireCalls
}

func (s *relaySessionTestSource) legacyReadCallCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.legacyReadCalls
}

func (s *relaySessionTestSource) legacySubscribeCallCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.legacySubCalls
}

func (s *relaySessionTestSource) startTurnCallCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.startTurnCalls
}

type scriptedRelaySessionLease struct {
	mu sync.Mutex

	readResult  appsource.RelayReadResult
	readErr     error
	readFunc    func(appwire.ThreadReadParams) (appsource.RelayReadResult, error)
	readHook    func()
	deliveries  chan appsource.RelayDelivery
	listenErr   error
	closeHook   func()
	readCalls   int
	listenCalls int
	closeCalls  int
}

func (l *scriptedRelaySessionLease) Read(_ context.Context, params appwire.ThreadReadParams) (appsource.RelayReadResult, error) {
	l.mu.Lock()
	l.readCalls++
	result, err, readFunc, hook := l.readResult, l.readErr, l.readFunc, l.readHook
	l.mu.Unlock()
	if hook != nil {
		hook()
	}
	if readFunc != nil {
		return readFunc(params)
	}
	return result, err
}

type routePublishingTestLease struct {
	appsource.RelaySessionLease
}

func routeAwareTestLease(lease appsource.RelaySessionLease) appsource.RelaySessionRoutePublicationLease {
	return &routePublishingTestLease{RelaySessionLease: lease}
}

func (l *routePublishingTestLease) ReadWithRoutePublication(
	ctx context.Context,
	params appwire.ThreadReadParams,
	routes *appsource.RelayRoutePublication,
) (appsource.RelayReadResult, error) {
	if routes != nil && routes.Begin != nil {
		routes.Begin()
	}
	result, err := l.Read(ctx, params)
	if err == nil && routes != nil && routes.Publish != nil {
		if err := routes.Publish(ctx, result.Response.Thread); err != nil {
			return appsource.RelayReadResult{}, err
		}
	}
	return result, err
}

func (l *scriptedRelaySessionLease) Listen(context.Context) (<-chan appsource.RelayDelivery, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.listenCalls++
	return l.deliveries, l.listenErr
}

func (l *scriptedRelaySessionLease) Close() {
	l.mu.Lock()
	l.closeCalls++
	hook := l.closeHook
	l.mu.Unlock()
	if hook != nil {
		hook()
	}
}

func (l *scriptedRelaySessionLease) readCallCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.readCalls
}

func (l *scriptedRelaySessionLease) listenCallCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.listenCalls
}

func (l *scriptedRelaySessionLease) closeCallCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.closeCalls
}

type recordingRelayHandoff struct {
	once      sync.Once
	committed chan struct{}
	aborted   chan struct{}
	onCommit  func()
	stale     bool
}

type guardedRelayHandoff struct {
	mu sync.Mutex

	prepareAllowed bool
	commitAllowed  bool
	onPrepare      func()
	prepared       bool
	prepareCalls   int
	commitCalls    int
	abortCalls     int
}

func (h *guardedRelayHandoff) Prepare() bool {
	h.mu.Lock()
	h.prepareCalls++
	hook := h.onPrepare
	allowed := h.prepareAllowed
	if allowed {
		h.prepared = true
	}
	h.mu.Unlock()
	if hook != nil {
		hook()
	}
	return allowed
}

func (h *guardedRelayHandoff) Commit() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.commitCalls++
	return h.prepared && h.commitAllowed
}

func (h *guardedRelayHandoff) Abort() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.abortCalls++
	return true
}

func (h *guardedRelayHandoff) isPrepared() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.prepared
}

func (h *guardedRelayHandoff) callCounts() (int, int, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.prepareCalls, h.commitCalls, h.abortCalls
}

func (h *recordingRelayHandoff) Prepare() bool {
	return !h.stale
}

func (h *recordingRelayHandoff) Commit() bool {
	won := false
	h.once.Do(func() {
		won = !h.stale
		close(h.committed)
		if h.onCommit != nil {
			h.onCommit()
		}
	})
	return won
}

func (h *recordingRelayHandoff) Abort() bool {
	won := false
	h.once.Do(func() {
		won = true
		close(h.aborted)
	})
	return won
}
