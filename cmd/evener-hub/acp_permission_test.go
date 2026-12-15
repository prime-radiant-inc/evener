package hub

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/testwait"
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

// awaitWorkerRelay waits for the admitted client's subscribed read to hold a
// live relay connection. SessionToolsSupported is only the negotiated feature
// bit: a failed registration clears the binding while leaving it true, so the
// daemon's acceptance or refusal below is the proof that a binding exists.
func awaitWorkerRelay(t *testing.T, source *appsource.LocalDaemonSource, ref appwire.Ref) {
	t.Helper()
	testwait.Until(t, "worker relay connection live", func() bool {
		supported, known := source.SessionToolsSupported(ref)
		return known && supported
	})
}

func TestHubACPPermissionReachesOwningWorker(t *testing.T) {
	const ref = "local:workspace"
	daemon, results := newACPPermissionDaemon(t, ref)
	card := appwire.ACPPermission{RequestID: "boot.18", Options: []appwire.ACPPermissionOption{{OptionID: "allow-this:42"}}}
	daemon.SetACPPermissions([]appwire.ACPPermission{card})
	upstream := httptest.NewServer(http.HandlerFunc(daemon.AppServer().ServeWebSocket))
	defer upstream.Close()
	source := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
		return []appsource.LocalDaemonEntry{{Entry: rendezvous.Entry{SourceID: "local", ThreadID: "instance", SessionID: "instance", WorkspaceRef: ref, Endpoint: upstream.URL, Protocol: appwire.ProtocolVersion}}}
	}, http.DefaultClient)
	cfg := testWebConfig(t, hubcore.WebConfig{
		AuthToken:   matrixFixtureCredential,
		HubID:       "hub-test",
		ResumeLocks: hubcore.NewResumeLocks(),
	})
	srv, web := startHubRPCTestServer(t, cfg)
	t.Cleanup(srv.Close)
	web.sources.Add(source)
	cookie := matrixCookie(t, srv)
	client := matrixDial(t, srv, http.Header{"Cookie": []string{cookie.Name + "=" + cookie.Value}}, "token="+url.QueryEscape(matrixFixtureCredential))
	relayRef, err := appwire.ParseRef(ref)
	if err != nil {
		t.Fatal(err)
	}
	// The ordinary subscribed read is the production path that holds the
	// daemon's runtime binding open for a human decision.
	if _, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: ref}); err != nil {
		t.Fatalf("subscribed read: %v", err)
	}
	awaitWorkerRelay(t, source, relayRef)
	p := appwire.ACPPermissionResolveParams{Ref: ref, RequestID: card.RequestID, OptionID: card.Options[0].OptionID}
	if err := client.Request(t.Context(), appwire.MethodEvenerACPPermissionResolve, p, nil); err != nil {
		t.Fatal(err)
	}
	// The daemon's resolver is reachable only through the actor-proof check in
	// server/appwire_acp_permission.go, so receiving this exact decision proves
	// the admitted human reached that check.
	if got := <-results; got != [2]string{p.RequestID, p.OptionID} {
		t.Fatalf("reply %v", got)
	}
}

func TestHubACPPermissionRefusedWhenWorkerBindingRegistrationFails(t *testing.T) {
	const ref = "local:workspace"
	daemon, results := newACPPermissionDaemon(t, ref)
	// The daemon keeps serving the same ref but rejects the relay's runtime
	// binding because its instance no longer matches.
	identity, err := server.PrepareAppIdentityForRef("local", "replacement-instance", ref, "")
	if err != nil {
		t.Fatal(err)
	}
	daemon.ReplaceAppIdentity(identity, nil)
	daemon.SetACPPermissionResolver(func(id, option string) error { results <- [2]string{id, option}; return nil })
	card := appwire.ACPPermission{RequestID: "boot.1", Options: []appwire.ACPPermissionOption{{OptionID: "allow-this:1"}}}
	daemon.SetACPPermissions([]appwire.ACPPermission{card})
	upstream := httptest.NewServer(http.HandlerFunc(daemon.AppServer().ServeWebSocket))
	t.Cleanup(upstream.Close)
	source := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
		return []appsource.LocalDaemonEntry{{Entry: rendezvous.Entry{SourceID: "local", ThreadID: "instance", SessionID: "instance", WorkspaceRef: ref, Endpoint: upstream.URL, Protocol: appwire.ProtocolVersion}}}
	}, http.DefaultClient)
	cfg := testWebConfig(t, hubcore.WebConfig{
		AuthToken:   matrixFixtureCredential,
		HubID:       "hub-test",
		ResumeLocks: hubcore.NewResumeLocks(),
	})
	srv, web := startHubRPCTestServer(t, cfg)
	t.Cleanup(srv.Close)
	web.sources.Add(source)
	cookie := matrixCookie(t, srv)
	human := matrixDial(t, srv, http.Header{"Cookie": []string{cookie.Name + "=" + cookie.Value}}, "token="+url.QueryEscape(matrixFixtureCredential))
	relayRef, err := appwire.ParseRef(ref)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := human.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: ref}); err != nil {
		t.Fatalf("subscribed read: %v", err)
	}
	awaitWorkerRelay(t, source, relayRef)
	// The relay is connected and its negotiated session-tools feature bit is
	// set, but the daemon rejected the runtime binding. The feature bit alone
	// must not make the decision succeed.
	if supported, known := source.SessionToolsSupported(relayRef); !known || !supported {
		t.Fatalf("relay session-tools feature = (%t, %t), want the negotiated bit after the rejected binding", supported, known)
	}
	if err := human.Request(t.Context(), appwire.MethodEvenerACPPermissionResolve,
		appwire.ACPPermissionResolveParams{Ref: ref, RequestID: card.RequestID, OptionID: "allow-this:1"}, nil); err == nil {
		t.Fatal("human decision succeeded without a registered worker binding")
	}
	select {
	case got := <-results:
		t.Fatalf("decision without a registered binding reached resolver: %v", got)
	default:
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

	cookie := matrixCookie(t, srv)
	human := matrixDial(t, srv, http.Header{"Cookie": []string{cookie.Name + "=" + cookie.Value}}, "token="+url.QueryEscape(matrixFixtureCredential))
	relayRef, err := appwire.ParseRef(ref)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := human.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: ref}); err != nil {
		t.Fatalf("subscribed read: %v", err)
	}
	awaitWorkerRelay(t, source, relayRef)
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
	awaitWorkerRelay(t, source, relayRef)
	// A session ticket is admitted as a session actor, so this denial takes the
	// hub's human-only admission branch (requireHumanClient), not the daemon's
	// actor-proof branch.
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
	// The denial must leave the same bound permission pending and the relay
	// connected for the admitted human's later decision.
	awaitWorkerRelay(t, source, relayRef)
	if err := human.Request(t.Context(), appwire.MethodEvenerACPPermissionResolve,
		appwire.ACPPermissionResolveParams{Ref: ref, RequestID: pending.RequestID, OptionID: "allow-this:2"}, nil); err != nil {
		t.Fatalf("human decision after session denial: %v", err)
	}
	if got := <-results; got != [2]string{pending.RequestID, "allow-this:2"} {
		t.Fatalf("human reply %v", got)
	}
}
