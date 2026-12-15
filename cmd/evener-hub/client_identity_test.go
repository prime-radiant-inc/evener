package hub

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubedge"
	"primeradiant.com/evener/rendezvous"
)

// withHumanClient synthesizes a human actor for tests that exercise the
// human-only gates directly. Production admission never defaults to human.
func withHumanClient(ctx context.Context) context.Context {
	return withClientActor(ctx, clientActor{Kind: clientActorHuman})
}

func TestClientActorRequiresPositiveAdmission(t *testing.T) {
	if isHumanClient(context.Background()) {
		t.Fatal("a request with no admitted actor was treated as human")
	}
	if err := requireHumanClient(context.Background()); err == nil {
		t.Fatal("a request with no admitted actor passed the human gate")
	}
	human := withHumanClient(context.Background())
	if !isHumanClient(human) {
		t.Fatal("a positively admitted non-session caller was not human")
	}
	if err := requireHumanClient(human); err != nil {
		t.Fatalf("human client refused: %v", err)
	}
	for name, ctx := range map[string]context.Context{
		"session": withClientActor(context.Background(), clientActor{Kind: clientActorSession, SessionRef: "local:sess-1"}),
		"bearer":  withClientActor(context.Background(), clientActor{Kind: clientActorBearer}),
	} {
		if isHumanClient(ctx) {
			t.Fatalf("%s actor was treated as human", name)
		}
		if err := requireHumanClient(ctx); err == nil {
			t.Fatalf("%s actor passed the human gate", name)
		}
	}
}

func TestAdmitSessionConnectionClassifiesHumanOnce(t *testing.T) {
	if ctx := admitSessionConnection(context.Background(), hubcore.WebConfig{}); isHumanClient(ctx) {
		t.Fatal("a connection with no admitted actor became human")
	}
	noToken := (&WebServer{cfg: hubcore.WebConfig{}}).admitRPCRequest(httptest.NewRequest(http.MethodGet, "/rpc", nil))
	if isHumanClient(noToken) {
		t.Fatal("a no-token request with no cookie was treated as human")
	}
	if actor, ok := clientActorFrom(noToken); !ok || actor.Kind != clientActorBearer {
		t.Fatalf("no-token actor = %+v, %v; want bearer", actor, ok)
	}
	if err := requireHumanClient(noToken); err == nil {
		t.Fatal("a no-token request with no cookie passed the human gate")
	}
	human := admittedHumanContext(t, hubcore.WebConfig{}, "fixture-hub-token")
	if !isHumanClient(human) {
		t.Fatal("a connection admitted by a genuine issued cookie was not human")
	}
	session := withClientActor(context.Background(), clientActor{Kind: clientActorSession, SessionRef: "local:sess-1"})
	admitted := admitSessionConnection(session, hubcore.WebConfig{})
	if isHumanClient(admitted) {
		t.Fatal("admission replaced a session actor with human")
	}
	if actor, ok := clientActorFrom(admitted); !ok || actor.SessionRef != "local:sess-1" {
		t.Fatalf("session actor = %+v, %v; want local:sess-1", actor, ok)
	}
}

func issuedCookie(t *testing.T, token string) *http.Cookie {
	t.Helper()
	recorder := httptest.NewRecorder()
	hubedge.HandleAuth(token).ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/auth/"+token, nil))
	for _, cookie := range recorder.Result().Cookies() {
		return cookie
	}
	t.Fatal("sign-in issued no cookie")
	return nil
}

// admittedHumanContext runs the real edge and connection admission with a
// cookie issued by the real sign-in handler. Tests must not synthesize an
// actor context in place of admission.
func admittedHumanContext(t *testing.T, cfg hubcore.WebConfig, token string) context.Context {
	t.Helper()
	cfg.AuthToken = token
	cookie := issuedCookie(t, token)
	req := httptest.NewRequest(http.MethodGet, "/rpc?token="+url.QueryEscape(token), nil)
	req.AddCookie(cookie)
	web := &WebServer{cfg: cfg}
	return admitSessionConnection(web.admitRPCRequest(req), cfg)
}

func TestAdmitRPCRequestCredentialMatrix(t *testing.T) {
	const token = "fixture-hub-token"
	s := &WebServer{cfg: hubcore.WebConfig{AuthToken: token}}
	cookie := issuedCookie(t, token)
	if cookie == nil {
		t.Fatal("missing issued cookie")
	}

	cookieOnly := httptest.NewRequest(http.MethodGet, "/rpc", nil)
	cookieOnly.AddCookie(cookie)
	if actor, ok := clientActorFrom(s.admitRPCRequest(cookieOnly)); !ok || actor.Kind != clientActorBearer {
		t.Fatalf("cookie-only actor = %+v, %v; want non-human bearer", actor, ok)
	}

	queryOnly := httptest.NewRequest(http.MethodGet, "/rpc?token="+url.QueryEscape(token), nil)
	if actor, ok := clientActorFrom(s.admitRPCRequest(queryOnly)); !ok || actor.Kind != clientActorBearer {
		t.Fatalf("query-only actor = %+v, %v; want non-human bearer", actor, ok)
	}

	browser := httptest.NewRequest(http.MethodGet, "/rpc?token="+token, nil)
	browser.AddCookie(cookie)
	if actor, ok := clientActorFrom(s.admitRPCRequest(browser)); !ok || actor.Kind != clientActorHuman {
		t.Fatalf("browser cookie+query actor = %+v, %v; want human", actor, ok)
	}

	bearer := httptest.NewRequest(http.MethodGet, "/rpc", nil)
	bearer.Header.Set("Authorization", "Bearer "+token)
	if actor, ok := clientActorFrom(s.admitRPCRequest(bearer)); !ok || actor.Kind != clientActorBearer {
		t.Fatalf("raw bearer actor = %+v, %v; want bearer", actor, ok)
	}

	bearerCookie := httptest.NewRequest(http.MethodGet, "/rpc", nil)
	bearerCookie.Header.Set("Authorization", "Bearer "+token)
	bearerCookie.AddCookie(cookie)
	if actor, ok := clientActorFrom(s.admitRPCRequest(bearerCookie)); !ok || actor.Kind != clientActorHuman {
		t.Fatalf("raw bearer+cookie actor = %+v, %v; want human", actor, ok)
	}

	session := withClientActor(context.Background(), clientActor{Kind: clientActorSession, SessionRef: "local:sess-1"})
	sessionReq := httptest.NewRequest(http.MethodGet, "/rpc", nil).WithContext(session)
	if actor, ok := clientActorFrom(s.admitRPCRequest(sessionReq)); !ok || actor.Kind != clientActorSession {
		t.Fatalf("session actor = %+v, %v; want session", actor, ok)
	}
}

func TestApprovalMethodsRefuseMissingActor(t *testing.T) {
	ops := &sessionOperations{}
	missing := context.Background()
	session := withClientActor(missing, clientActor{Kind: clientActorSession, SessionRef: "local:sess-1"})
	bearer := withClientActor(missing, clientActor{Kind: clientActorBearer})
	for name, ctx := range map[string]context.Context{"missing": missing, "session": session, "bearer": bearer} {
		if _, err := ops.resolveACPPermission(ctx, appwire.ACPPermissionResolveParams{Ref: "local:sess-1", RequestID: "req", OptionID: "yes"}); err == nil {
			t.Fatalf("ACP permission resolve admitted a %s actor", name)
		}
		if _, err := ops.resolveApproval(ctx, appwire.SandboxEscalationResolveParams{Ref: "local:sess-1", EscalationID: "esc"}); err == nil {
			t.Fatalf("sandbox escalation resolve admitted a %s actor", name)
		}
	}
}

func TestHumanHostHandler(t *testing.T) {
	called := false
	h := humanHostHandler(func(context.Context, struct{}) (struct{}, error) {
		called = true
		return struct{}{}, nil
	})
	if _, err := h(context.Background(), struct{}{}); err == nil {
		t.Fatal("missing actor passed the host gate")
	}
	session := withClientActor(context.Background(), clientActor{Kind: clientActorSession, SessionRef: "local:sess-1"})
	if _, err := h(session, struct{}{}); err == nil {
		t.Fatal("session actor passed the host gate")
	}
	bearer := withClientActor(context.Background(), clientActor{Kind: clientActorBearer})
	if _, err := h(bearer, struct{}{}); err == nil {
		t.Fatal("bearer actor passed the host gate")
	}
	if called {
		t.Fatal("a refused caller reached the host handler")
	}
	if _, err := h(withHumanClient(context.Background()), struct{}{}); err != nil {
		t.Fatalf("human client refused: %v", err)
	}
	if !called {
		t.Fatal("human client did not reach the host handler")
	}
}

func TestSessionForBearer(t *testing.T) {
	entries := []appsource.LocalDaemonEntry{{
		Entry:     rendezvous.Entry{HubToken: "session-token", SessionID: "sess-1", WorkspaceRef: "local:sess-1"},
		SessionID: "sess-1",
	}}
	source := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry { return entries }, nil)
	registry := appsource.NewRegistry()
	registry.Add(source)
	s := &WebServer{sources: registry}

	req := httptest.NewRequest(http.MethodGet, "/rpc", nil)
	req.Header.Set("Authorization", "Bearer session-token")
	if ref, ok := s.sessionForBearer(req); !ok || ref != "local:sess-1" {
		t.Fatalf("sessionForBearer = %q, %v; want local:sess-1, true", ref, ok)
	}

	req.Header.Set("Authorization", "Bearer other-token")
	if _, ok := s.sessionForBearer(req); ok {
		t.Fatal("an unknown bearer token was admitted as a session")
	}

	raw := appsource.NewLocalDaemonSource("local", func() []rendezvous.Entry {
		return []rendezvous.Entry{{HubToken: "raw-token", SessionID: "sess-2", WorkspaceRef: "local:sess-2"}}
	}, nil)
	rawRegistry := appsource.NewRegistry()
	rawRegistry.Add(raw)
	s.sources = rawRegistry
	req.Header.Set("Authorization", "Bearer raw-token")
	if ref, ok := s.sessionForBearer(req); !ok || ref != "local:sess-2" {
		t.Fatalf("roster entry sessionForBearer = %q, %v; want local:sess-2, true", ref, ok)
	}

	cookieReq := httptest.NewRequest(http.MethodGet, "/rpc", nil)
	cookieReq.AddCookie(&http.Cookie{Name: "session", Value: "session-token"})
	if _, ok := s.sessionForBearer(cookieReq); ok {
		t.Fatal("a cookie was accepted as a session credential")
	}
}

func TestSessionTokenUsesPerSpawnMinter(t *testing.T) {
	h := &HubSpawner{HubToken: "shared", NewToken: func() (string, error) { return "per-session", nil }}
	if got, err := h.sessionToken(); err != nil || got != "per-session" {
		t.Fatal("per-spawn minter was not used")
	}
	h.NewToken = nil
	if got, err := h.sessionToken(); err != nil || got != "shared" {
		t.Fatal("fixed token fallback was not used")
	}
}
