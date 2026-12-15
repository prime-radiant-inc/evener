package hub

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/rendezvous"
	"primeradiant.com/evener/server"
)

func TestHubACPPermissionReachesOwningWorker(t *testing.T) {
	const ref = "local:workspace"
	daemon := server.NewServer(server.ServerConfig{})
	identity, err := server.PrepareAppIdentityForRef("local", "instance", ref, "")
	if err != nil {
		t.Fatal(err)
	}
	daemon.ReplaceAppIdentity(identity, nil)
	card := appwire.ACPPermission{RequestID: "boot.18", Options: []appwire.ACPPermissionOption{{OptionID: "allow-this:42"}}}
	daemon.SetACPPermissions([]appwire.ACPPermission{card})
	results := make(chan [2]string, 1)
	daemon.SetACPPermissionResolver(func(id, option string) error { results <- [2]string{id, option}; return nil })
	upstream := httptest.NewServer(http.HandlerFunc(daemon.AppServer().ServeWebSocket))
	defer upstream.Close()
	registry := appsource.NewRegistry()
	registry.Add(appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
		return []appsource.LocalDaemonEntry{{Entry: withSyntheticIdentity(rendezvous.Entry{SourceID: "local", ThreadID: "instance", SessionID: "instance", WorkspaceRef: ref, Endpoint: upstream.URL, Protocol: appwire.ProtocolVersion})}}
	}, http.DefaultClient))
	client := dialHubClientForConfig(t, hubcore.WebConfig{}, registry)
	p := appwire.ACPPermissionResolveParams{Ref: ref, RequestID: card.RequestID, OptionID: card.Options[0].OptionID}
	if err := client.Request(t.Context(), appwire.MethodEvenerACPPermissionResolve, p, nil); err != nil {
		t.Fatal(err)
	}
	if got := <-results; got != [2]string{p.RequestID, p.OptionID} {
		t.Fatalf("reply %v", got)
	}
}
