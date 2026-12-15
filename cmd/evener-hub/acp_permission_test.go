package hub

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/rendezvous"
	"primeradiant.com/evener/server"
)

func newACPPermissionDaemon(t *testing.T, ref string) (*server.Server, chan [2]string) {
	t.Helper()
	daemon := server.NewServer(server.ServerConfig{ACPHarness: "fixture"})
	identity, err := server.PrepareAppIdentityForRef("local", "instance", ref, "")
	if err != nil {
		t.Fatal(err)
	}
	daemon.ReplaceAppIdentity(identity, nil)
	daemon.SetSessionTools(func() *agent.Session { return nil })
	results := make(chan [2]string, 4)
	daemon.SetACPPermissionResolver(func(id, option string) error { results <- [2]string{id, option}; return nil })
	return daemon, results
}

func TestHubACPPermissionReachesOwningWorker(t *testing.T) {
	const ref = "local:workspace"
	daemon, results := newACPPermissionDaemon(t, ref)
	card := appwire.ACPPermission{RequestID: "boot.18", Options: []appwire.ACPPermissionOption{{OptionID: "allow-this:42"}}}
	daemon.SetACPPermissions([]appwire.ACPPermission{card})
	upstream := httptest.NewServer(http.HandlerFunc(daemon.AppServer().ServeWebSocket))
	defer upstream.Close()
	registry := appsource.NewRegistry()
	source := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
		return []appsource.LocalDaemonEntry{{Entry: rendezvous.Entry{SourceID: "local", ThreadID: "instance", SessionID: "instance", WorkspaceRef: ref, Endpoint: upstream.URL, Protocol: appwire.ProtocolVersion}}}
	}, http.DefaultClient)
	registry.Add(source)
	client := dialHubClientForConfig(t, hubcore.WebConfig{HubID: "hub-test"}, registry)
	relayRef, err := appwire.ParseRef(ref)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := source.AcquireRelaySession(relayRef)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lease.Close)
	if _, err := lease.Read(t.Context(), appwire.ThreadReadParams{Ref: ref}); err != nil {
		t.Fatal(err)
	}
	p := appwire.ACPPermissionResolveParams{Ref: ref, RequestID: card.RequestID, OptionID: card.Options[0].OptionID}
	if err := client.Request(t.Context(), appwire.MethodEvenerACPPermissionResolve, p, nil); err != nil {
		t.Fatal(err)
	}
	if got := <-results; got != [2]string{p.RequestID, p.OptionID} {
		t.Fatalf("reply %v", got)
	}
}

func TestHubACPPermissionBoundTicketDeniedThenHuman(t *testing.T) {
	const ref = "local:workspace"
	daemon, results := newACPPermissionDaemon(t, ref)
	upstream := httptest.NewServer(http.HandlerFunc(daemon.AppServer().ServeWebSocket))
	t.Cleanup(upstream.Close)
	cfg := testWebConfig(t, hubcore.WebConfig{
		AuthToken:   matrixFixtureCredential,
		HubID:       "hub-test",
		ResumeLocks: hubcore.NewResumeLocks(),
	})
	srv, web := startHubRPCTestServer(t, cfg)
	t.Cleanup(srv.Close)
	source := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
		return []appsource.LocalDaemonEntry{{Entry: rendezvous.Entry{
			SourceID: "local", ThreadID: "instance", SessionID: "instance", WorkspaceRef: ref,
			Endpoint: upstream.URL, Protocol: appwire.ProtocolVersion, HubToken: matrixSessionTicket,
		}}}
	}, http.DefaultClient)
	web.sources.Add(source)
	relayRef, err := appwire.ParseRef(ref)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := source.AcquireRelaySession(relayRef)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lease.Close)
	if _, err := lease.Read(t.Context(), appwire.ThreadReadParams{Ref: ref}); err != nil {
		t.Fatal(err)
	}

	cookie := matrixCookie(t, srv)
	human := matrixDial(t, srv, http.Header{"Cookie": []string{cookie.Name + "=" + cookie.Value}}, "")
	first := appwire.ACPPermission{RequestID: "boot.1", Options: []appwire.ACPPermissionOption{{OptionID: "allow-this:1"}}}
	daemon.SetACPPermissions([]appwire.ACPPermission{first})
	if err := human.Request(t.Context(), appwire.MethodEvenerACPPermissionResolve,
		appwire.ACPPermissionResolveParams{Ref: ref, RequestID: first.RequestID, OptionID: "allow-this:1"}, nil); err != nil {
		t.Fatalf("bind and resolve: %v", err)
	}
	if got := <-results; got != [2]string{first.RequestID, "allow-this:1"} {
		t.Fatalf("first reply %v", got)
	}

	pending := appwire.ACPPermission{RequestID: "boot.2", Options: []appwire.ACPPermissionOption{{OptionID: "allow-this:2"}}}
	daemon.SetACPPermissions([]appwire.ACPPermission{pending})
	session := matrixDial(t, srv, matrixBearer(matrixSessionTicket), "")
	if err := session.Request(t.Context(), appwire.MethodEvenerACPPermissionResolve,
		appwire.ACPPermissionResolveParams{Ref: ref, RequestID: pending.RequestID, OptionID: "allow-this:2"}, nil); err == nil {
		t.Fatal("session ticket decision was not refused")
	}
	select {
	case got := <-results:
		t.Fatalf("session decision reached resolver: %v", got)
	default:
	}
	if err := human.Request(t.Context(), appwire.MethodEvenerACPPermissionResolve,
		appwire.ACPPermissionResolveParams{Ref: ref, RequestID: pending.RequestID, OptionID: "allow-this:2"}, nil); err != nil {
		t.Fatalf("human decision after session denial: %v", err)
	}
	if got := <-results; got != [2]string{pending.RequestID, "allow-this:2"} {
		t.Fatalf("human reply %v", got)
	}
}
