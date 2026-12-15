package hub

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/appserver"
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
	client := dialHubRPC(t, hub)
	t.Cleanup(func() { _ = client.Close() })
	mustInitializeHubClient(t, client)
	return client
}

// humanRPCConfig opts a test hub into the hub edge's real credential. Pair it
// with newHumanRPCServer or dialHubRPCAdmittedHuman; tests that do not need
// human-only RPCs keep the default unauthenticated shape.
func humanRPCConfig(cfg hubcore.WebConfig) hubcore.WebConfig {
	cfg.AuthToken = matrixFixtureCredential
	return cfg
}

func newHumanRPCServer(t *testing.T, cfg hubcore.WebConfig) (*httptest.Server, *WebServer) {
	t.Helper()
	return newHubRPCTestServerWithWeb(t, humanRPCConfig(cfg))
}

// dialHubRPCAdmittedHuman signs in through the real /auth handler and dials
// /rpc with the issued cookie, so the connection carries positive human
// admission instead of a synthesized actor context.
func dialHubRPCAdmittedHuman(t *testing.T, hub *httptest.Server) *appwire.Client {
	t.Helper()
	cookie := matrixCookie(t, hub)
	client := matrixDial(t, hub, http.Header{"Cookie": []string{cookie.Name + "=" + cookie.Value}}, "token="+url.QueryEscape(matrixFixtureCredential))
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// dialHubRPCBearer authenticates with the raw hub token, which admission
// classifies as a non-human bearer.
func dialHubRPCBearer(t *testing.T, hub *httptest.Server) *appwire.Client {
	t.Helper()
	client := matrixDial(t, hub, matrixBearer(matrixFixtureCredential), "")
	t.Cleanup(func() { _ = client.Close() })
	return client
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

// newWebSourceTestServer starts a hub web server over the given sources on a
// fresh httptest listener and returns the running server. The server closes
// when the test ends. Tests that need the *WebServer itself (to wire an
// onChange hook or add sources after startup) build it inline instead.
func newWebSourceTestServer(t *testing.T, sources ...appsource.Source) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(nil)
	web := NewWebServer(hubcore.WebConfig{HubAddr: srv.Listener.Addr().String(), Past: hubcore.NewPastIndex("")})
	for _, source := range sources {
		web.sources.Add(source)
	}
	srv.Config.Handler = web.Handler()
	srv.Start()
	t.Cleanup(srv.Close)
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
