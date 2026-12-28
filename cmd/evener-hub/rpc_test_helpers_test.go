package hub

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/rendezvous"
	daemonserver "primeradiant.com/evener/server"
)

// setAppIdentity prepares and installs an empty-history AppWire identity for
// srv, failing the test if PrepareAppIdentityForRef rejects the inputs.
func setAppIdentity(t testing.TB, srv *daemonserver.Server, sourceID, threadID string) {
	t.Helper()
	if sourceID == "" {
		sourceID = appwire.LocalSourceID
	}
	ref := appwire.Ref{SourceID: sourceID, ThreadID: threadID}.String()
	prepared, err := daemonserver.PrepareAppIdentityForRef(sourceID, threadID, ref, "")
	if err != nil {
		t.Fatalf("PrepareAppIdentityForRef(%q, %q, %q): %v", sourceID, threadID, ref, err)
	}
	srv.ReplaceAppIdentity(prepared, nil)
}

// mustInitializeHubClient completes the initialize handshake a hub RPC client
// performs before its first request, failing the test on any error.
func mustInitializeHubClient(t *testing.T, client *appwire.Client) {
	t.Helper()
	if _, err := client.Initialize(context.Background(), appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
}

// dialHubRPCInitialized dials the hub's RPC endpoint, closes the client when
// the test ends, and completes the initialize handshake, failing the test on
// any error. It is the dialHubRPC equivalent for tests that immediately
// initialize; tests that need the connection in some other state keep
// dialHubRPC.
func dialHubRPCInitialized(t *testing.T, hub *httptest.Server) *appwire.Client {
	t.Helper()
	return dialHubRPCInitializedContext(context.Background(), t, hub)
}

// dialHubRPCInitializedContext is dialHubRPCInitialized with the caller's
// context for the initialize handshake, for tests whose context carries a
// timeout.
func dialHubRPCInitializedContext(ctx context.Context, t *testing.T, hub *httptest.Server) *appwire.Client {
	t.Helper()
	client := dialHubRPC(t, hub)
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.Initialize(ctx, appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	return client
}

// setRelayIdleInterval overrides the relay idle backstop for the rest of the
// test and restores the previous interval when the test ends.
func setRelayIdleInterval(t testing.TB, interval time.Duration) {
	t.Helper()
	previous := hubRelayIdleInterval
	hubRelayIdleInterval = interval
	t.Cleanup(func() { hubRelayIdleInterval = previous })
}

// captureHubRelay routes the package's relay observer into the returned getter
// for the rest of the test and restores any observer installed before it. The
// getter reports the relay built by the next newHubAppServer call.
func captureHubRelay(t testing.TB) func() *hubRelay {
	t.Helper()
	var relays *hubRelay
	previous := observeHubRelay
	observeHubRelay = func(got *hubRelay) { relays = got }
	t.Cleanup(func() { observeHubRelay = previous })
	return func() *hubRelay { return relays }
}

// newRelayTestServerWithConfig serves a hub app server for source with cfg on
// a fresh httptest WebSocket server closed at test end. Any setup callbacks
// run before the server accepts connections.
func newRelayTestServerWithConfig(t testing.TB, cfg hubcore.WebConfig, source appsource.Source, setup ...func(*appserver.Server)) (*httptest.Server, *appserver.Server) {
	t.Helper()
	sources := appsource.NewRegistry()
	sources.Add(source)
	appServer := newHubAppServer(testWebConfig(t, cfg), sources)
	for _, fn := range setup {
		fn(appServer)
	}
	hub := httptest.NewServer(http.HandlerFunc(appServer.ServeWebSocket))
	t.Cleanup(hub.Close)
	return hub, appServer
}

// echoRelayRead answers a relay session read for params.Ref with a thread
// carrying that ref and a handoff that may prepare and commit.
func echoRelayRead(params appwire.ThreadReadParams) (appsource.RelayReadResult, error) {
	ref, err := appwire.ParseRef(params.Ref)
	if err != nil {
		return appsource.RelayReadResult{}, err
	}
	return appsource.RelayReadResult{
		Response: appwire.ThreadReadResponse{Thread: appwire.Thread{
			ID: ref.ThreadID, Source: ref.SourceID,
			Evener: appwire.EvenerThread{Ref: params.Ref},
		}},
		Handoff: &guardedRelayHandoff{prepareAllowed: true, commitAllowed: true},
	}, nil
}

// echoRelayLease is a RelaySession lease whose Read echoes params.Ref as a
// thread with a committable handoff. A test that gates a read wraps readFunc
// around echoRelayRead or sets the lease's readHook.
func echoRelayLease(deliveries chan appsource.RelayDelivery) *scriptedRelaySessionLease {
	return &scriptedRelaySessionLease{
		readFunc:   echoRelayRead,
		deliveries: deliveries,
	}
}

// subscribeRelayRoute dials an initialized hub client, subscribes it to ref,
// closes it at test end, and fails the test on any handshake error.
func subscribeRelayRoute(ctx context.Context, t *testing.T, hub *httptest.Server, ref string) *appwire.Client {
	t.Helper()
	client := dialHubRPCInitializedContext(ctx, t, hub)
	if _, err := client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: ref, Subscribe: true}); err != nil {
		t.Fatalf("ThreadRead %s: %v", ref, err)
	}
	return client
}

// subscribeRelayRootAndChild opens and subscribes one initialized client to
// each route: rootRef and childRef.
func subscribeRelayRootAndChild(ctx context.Context, t *testing.T, hub *httptest.Server, rootRef, childRef string) (root, child *appwire.Client) {
	t.Helper()
	return subscribeRelayRoute(ctx, t, hub, rootRef), subscribeRelayRoute(ctx, t, hub, childRef)
}

// relayRemapFixture owns the two generations of a relay target: the canonical
// ref and lease the first read resolves to, and the replacement the test
// switches to mid-flight.
type relayRemapFixture struct {
	oldCanonical appwire.Ref
	newCanonical appwire.Ref
	oldLease     *scriptedRelaySessionLease
	newLease     *scriptedRelaySessionLease

	mu       sync.Mutex
	resolved appwire.Ref
}

func newRelayRemapFixture(oldCanonical, newCanonical appwire.Ref, oldLease, newLease *scriptedRelaySessionLease) *relayRemapFixture {
	return &relayRemapFixture{
		oldCanonical: oldCanonical,
		newCanonical: newCanonical,
		oldLease:     oldLease,
		newLease:     newLease,
		resolved:     oldCanonical,
	}
}

// switchToNew makes later reads resolve to the replacement canonical ref.
func (f *relayRemapFixture) switchToNew() {
	f.mu.Lock()
	f.resolved = f.newCanonical
	f.mu.Unlock()
}

// source builds the switchable relay source: the resolver follows switchToNew
// and acquireRelay hands out the old lease for oldCanonical and the new lease
// for any other ref.
func (f *relayRemapFixture) source() *relaySessionTestSource {
	return &relaySessionTestSource{
		resolveRelay: func(appwire.ThreadReadParams) (appwire.Ref, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.resolved, nil
		},
		acquireRelay: func(ref appwire.Ref) (appsource.RelaySessionRoutePublicationLease, error) {
			if ref == f.oldCanonical {
				return routeAwareTestLease(f.oldLease), nil
			}
			return routeAwareTestLease(f.newLease), nil
		},
	}
}

// requireWireError asserts err carries an appwire wire error of the wanted
// code, failing the test when it does not, and returns the error for
// follow-up assertions on its other fields.
func requireWireError(t *testing.T, err error, want int) appwire.WireError {
	t.Helper()
	var wire appwire.WireError
	if !errors.As(err, &wire) || wire.Code != want {
		t.Fatalf("error = %v, want wire error code %d", err, want)
	}
	return wire
}

// newRebuiltPastIndex builds the past-thread index over the given glob and
// rebuilds it, failing the test if the rebuild reports an error.
func newRebuiltPastIndex(t testing.TB, glob string) *hubcore.PastIndex {
	t.Helper()
	past := closeOnCleanup(t, hubcore.NewPastIndex(glob))
	if _, err := past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	return past
}

// seedPastProjectState seeds one saved session's state directory the way the
// package's past-thread fixtures do: a fresh temp root, a
// projects/<slug>-0000000000/sessions tree, one session meta, and the rebuilt
// past index over the root's projects. An empty sessionID mints a fresh one;
// meta.ID is always set to the chosen id before saving. payload runs after the
// meta save and before the index rebuild so it can write the transcript, jobs
// log, or task store the index reads; it must be non-nil (pass an empty
// closure to seed state only).
func seedPastProjectState(t testing.TB, slug, sessionID string, meta schema.SessionMeta, payload func(stateDir, sessionID string)) (*hubcore.PastIndex, string, string) {
	t.Helper()
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", slug+"-0000000000")
	if err := os.MkdirAll(filepath.Join(stateDir, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if sessionID == "" {
		minted, err := identifier.NewSessionID()
		if err != nil {
			t.Fatal(err)
		}
		sessionID = minted
	}
	meta.ID = sessionID
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}
	payload(stateDir, sessionID)
	idx := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	return idx, sessionID, stateDir
}

// startRelayTestHub starts cfg with sources registered and closes the server
// when the test ends.
func startRelayTestHub(t *testing.T, cfg hubcore.WebConfig, sources ...appsource.Source) (*httptest.Server, *WebServer) {
	t.Helper()
	srv, web := startHubRPCTestServer(t, cfg)
	for _, source := range sources {
		web.sources.Add(source)
	}
	t.Cleanup(srv.Close)
	return srv, web
}

// newWebSourceTestServer starts a hub web server over the given sources on a
// fresh httptest listener and returns the running server. The server closes
// when the test ends. Tests that need the *WebServer itself (to wire an
// onChange hook or add sources after startup) call startHubRPCTestServer.
func newWebSourceTestServer(t *testing.T, sources ...appsource.Source) *httptest.Server {
	t.Helper()
	srv, _ := startRelayTestHub(t, hubcore.WebConfig{Past: hubcore.NewPastIndex("")}, sources...)
	return srv
}

// dispatchAppwire sends one AppWire request through router and returns the
// decoded response, failing the test on a marshal failure or a response of
// the wrong type. It is the one shape behind the package's typed dispatch*
// helpers: each keeps its name and passes its own receiver, context, and
// method.
func dispatchAppwire[T any](ctx context.Context, t *testing.T, router *appserver.Router, method string, params any) (T, error) {
	t.Helper()
	var zero T
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatalf("marshal %s params: %v", method, err)
	}
	result, err := router.Dispatch(ctx, appwire.Request{ID: appwire.NewIntID(1), Method: method, Params: raw})
	if err != nil {
		return zero, err
	}
	response, ok := result.(T)
	if !ok {
		t.Fatalf("%s response type = %T, want %T", method, result, zero)
	}
	return response, nil
}

// newTestSessionOperations builds hub session operations over the test's
// baseline config and sources.
func newTestSessionOperations(t *testing.T, cfg hubcore.WebConfig, sources ...appsource.Source) *sessionOperations {
	t.Helper()
	cfg = testWebConfig(t, cfg)
	registry := appsource.NewRegistry()
	for _, source := range sources {
		registry.Add(source)
	}
	server := appserver.NewServer(appserver.ServerConfig{ServerName: "hub", Version: "test", SourceID: "local"})
	return &sessionOperations{cfg: cfg, sources: registry, server: server, relays: newHubRelay(server, cfg, registry)}
}

// daemonWindowSource serves daemon over a fresh httptest WebSocket server and
// returns a one-entry local daemon source for threadID whose capabilities are
// caps.
func daemonWindowSource(t *testing.T, daemon *appserver.Server, threadID string, caps appwire.ThreadCapabilities) appsource.Source {
	t.Helper()
	daemonHTTP := httptest.NewServer(http.HandlerFunc(daemon.ServeWebSocket))
	t.Cleanup(daemonHTTP.Close)
	return appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
		return []appsource.LocalDaemonEntry{{
			Entry: rendezvous.Entry{
				Protocol: appwire.ProtocolVersion, Endpoint: "ws" + strings.TrimPrefix(daemonHTTP.URL, "http"), SourceID: "local",
				ThreadID: threadID, SessionID: threadID, WorkspaceRef: "local:" + threadID,
			},
			Capabilities: caps, CapabilitiesKnown: true,
		}}
	}, http.DefaultClient)
}

// remoteWindowHub scripts a remote hub whose roster lists threadID with caps
// and answers every other method through handle.
func remoteWindowHub(t *testing.T, threadID string, caps appwire.ThreadCapabilities, handle func(method string, raw json.RawMessage) any) (*appwire.Client, func() []remoteHubCall) {
	t.Helper()
	return newScriptedRemoteHub(t, func(method string, raw json.RawMessage) any {
		switch method {
		case appwire.MethodInitialize:
			return appwire.InitializeResponse{ProtocolVersion: appwire.ProtocolVersion, SourceID: "local"}
		case appwire.MethodThreadList:
			return appwire.ThreadListResponse{Data: []appwire.Thread{{
				ID: threadID, Source: "local", Evener: appwire.EvenerThread{Ref: "local:" + threadID, Capabilities: caps},
			}}}
		default:
			return handle(method, raw)
		}
	})
}
