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
	"primeradiant.com/evener/rendezvous"
)

const matrixFixtureCredential = "matrix-fixture-credential"
const matrixSessionTicket = "matrix-session-ticket"

func matrixServer(t *testing.T) (*recoverySandboxSource, *httptest.Server) {
	t.Helper()
	source := &recoverySandboxSource{}
	cfg := testWebConfig(t, hubcore.WebConfig{
		AuthToken:   matrixFixtureCredential,
		ResumeLocks: hubcore.NewResumeLocks(),
	})
	srv, web := startHubRPCTestServer(t, cfg)
	t.Cleanup(srv.Close)
	web.sources.Add(source)
	web.sources.Add(appsource.NewLocalDaemonSourceWithEntries("session-source", func() []appsource.LocalDaemonEntry {
		return []appsource.LocalDaemonEntry{{
			Entry:     rendezvous.Entry{HubToken: matrixSessionTicket, SessionID: "sess-1", WorkspaceRef: "local:sess-1"},
			SessionID: "sess-1",
		}}
	}, nil))
	return source, srv
}

func matrixCookie(t *testing.T, srv *httptest.Server) *http.Cookie {
	t.Helper()
	client := srv.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Get(srv.URL + "/auth/" + matrixFixtureCredential)
	if err != nil {
		t.Fatal("sign-in request failed")
	}
	defer resp.Body.Close()
	for _, cookie := range resp.Cookies() {
		return cookie
	}
	t.Fatal("sign-in issued no cookie")
	return nil
}

func matrixDial(t *testing.T, srv *httptest.Server, header http.Header, rawQuery string) *appwire.Client {
	t.Helper()
	endpoint := "ws" + srv.URL[len("http"):] + "/rpc"
	if rawQuery != "" {
		endpoint += "?" + rawQuery
	}
	transport, err := appwire.DialWebSocketWithHeaders(t.Context(), endpoint, srv.Client(), header)
	if err != nil {
		t.Fatal("dial failed")
	}
	client := appwire.NewClient(transport)
	client.Start(t.Context())
	if _, err := client.Initialize(t.Context(), appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}); err != nil {
		t.Fatal("initialize failed")
	}
	return client
}

func matrixBearer(token string) http.Header {
	return http.Header{"Authorization": []string{"Bearer " + token}}
}

func matrixEscalation(client *appwire.Client) error {
	return matrixEscalationID(client, "esc")
}

func matrixEscalationID(client *appwire.Client, id string) error {
	params := appwire.SandboxEscalationResolveParams{Ref: "local:owner", EscalationID: id, Approve: true}
	return client.Request(context.Background(), appwire.MethodEvenerSandboxEscalationResolve, params, nil)
}

func TestMatrixRawBearerCannotApprove(t *testing.T) {
	source, srv := matrixServer(t)
	client := matrixDial(t, srv, matrixBearer(matrixFixtureCredential), "")
	if err := matrixEscalation(client); err == nil {
		t.Fatal("raw bearer approval was not refused")
	}
	if len(source.approvals) != 0 {
		t.Fatal("raw bearer reached the resolver")
	}
	// Ordinary non-approval bearer clients keep working.
	if err := client.Request(context.Background(), appwire.MethodEvenerHostList, appwire.EmptyParams{}, nil); err != nil {
		t.Fatalf("ordinary bearer RPC refused: %v", err)
	}
}

func TestMatrixRawBearerWithCookieCanApprove(t *testing.T) {
	source, srv := matrixServer(t)
	cookie := matrixCookie(t, srv)
	header := matrixBearer(matrixFixtureCredential)
	header.Add("Cookie", cookie.Name+"="+cookie.Value)
	client := matrixDial(t, srv, header, "")
	if err := matrixEscalation(client); err != nil {
		t.Fatalf("hub bearer plus issued cookie approval refused: %v", err)
	}
	if len(source.approvals) != 1 {
		t.Fatalf("resolver received %d approvals, want 1", len(source.approvals))
	}
}

func TestMatrixSessionTicketCannotApprove(t *testing.T) {
	cases := []struct {
		name     string
		cookie   bool
		rawQuery string
	}{
		{name: "ticket"},
		{name: "ticket+cookie", cookie: true},
		{name: "ticket+raw URL credential", rawQuery: "token=" + url.QueryEscape(matrixFixtureCredential)},
		{name: "ticket+cookie+raw URL credential", cookie: true, rawQuery: "token=" + url.QueryEscape(matrixFixtureCredential)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			source, srv := matrixServer(t)
			header := matrixBearer(matrixSessionTicket)
			if tc.cookie {
				cookie := matrixCookie(t, srv)
				header.Add("Cookie", cookie.Name+"="+cookie.Value)
			}
			client := matrixDial(t, srv, header, tc.rawQuery)
			if err := matrixEscalation(client); err == nil {
				t.Fatal("session ticket approval was not refused")
			}
			if len(source.approvals) != 0 {
				t.Fatal("session ticket reached the resolver")
			}
		})
	}
}

func TestMatrixSessionTicketInURLRefused(t *testing.T) {
	_, srv := matrixServer(t)
	endpoint := "ws" + srv.URL[len("http"):] + "/rpc?token=" + url.QueryEscape(matrixSessionTicket)
	transport, err := appwire.DialWebSocketWithHeaders(t.Context(), endpoint, srv.Client(), nil)
	if err == nil {
		_ = transport.Close()
		t.Fatal("a session ticket in the URL credential was not refused")
	}
}

func TestMatrixInvalidTicketRefused(t *testing.T) {
	_, srv := matrixServer(t)
	cookie := matrixCookie(t, srv)
	header := matrixBearer("stale-session-ticket")
	header.Add("Cookie", cookie.Name+"="+cookie.Value)
	endpoint := "ws" + srv.URL[len("http"):] + "/rpc"
	transport, err := appwire.DialWebSocketWithHeaders(t.Context(), endpoint, srv.Client(), header)
	if err == nil {
		_ = transport.Close()
		t.Fatal("an invalid session ticket was not refused")
	}
}

func TestMatrixCookieAloneCannotApprove(t *testing.T) {
	_, srv := matrixServer(t)
	cookie := matrixCookie(t, srv)
	header := http.Header{"Cookie": []string{cookie.Name + "=" + cookie.Value}}
	endpoint := "ws" + srv.URL[len("http"):] + "/rpc"
	transport, err := appwire.DialWebSocketWithHeaders(t.Context(), endpoint, srv.Client(), header)
	if err == nil {
		_ = transport.Close()
		t.Fatal("cookie-only admission succeeded")
	}
}

func TestMatrixBrowserCookieCanApprove(t *testing.T) {
	source, srv := matrixServer(t)
	cookie := matrixCookie(t, srv)
	header := http.Header{"Cookie": []string{cookie.Name + "=" + cookie.Value}}
	client := matrixDial(t, srv, header, "token="+url.QueryEscape(matrixFixtureCredential))
	if err := matrixEscalation(client); err != nil {
		t.Fatalf("browser-issued cookie approval refused: %v", err)
	}
	if len(source.approvals) != 1 {
		t.Fatalf("resolver received %d approvals, want 1", len(source.approvals))
	}
}

func TestMatrixApprovalBypassingAdmissionRefused(t *testing.T) {
	ops := &sessionOperations{}
	if _, err := ops.resolveACPPermission(context.Background(), appwire.ACPPermissionResolveParams{Ref: "local:owner", RequestID: "req", OptionID: "yes"}); err == nil {
		t.Fatal("ACP permission resolve admitted a request with no actor")
	}
	if _, err := ops.resolveApproval(context.Background(), appwire.SandboxEscalationResolveParams{Ref: "local:owner", EscalationID: "esc"}); err == nil {
		t.Fatal("sandbox escalation resolve admitted a request with no actor")
	}
}
