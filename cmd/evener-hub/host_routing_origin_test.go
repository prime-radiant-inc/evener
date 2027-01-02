package hub

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appserver"
)

func TestServeAppWireRPCStampsBridgeOrigin(t *testing.T) {
	server := appserver.NewServer(appserver.ServerConfig{ServerName: "test-hub", Version: "0", SourceID: "local"})
	appserver.HandleTyped(server.Router(), "test/origin", func(ctx context.Context, _ struct{}) (string, error) {
		return hostRoutingOrigin(ctx), nil
	})
	ws := &WebServer{appRPC: server}
	httpSrv := httptest.NewServer(http.HandlerFunc(ws.serveAppWireRPC))
	defer httpSrv.Close()
	url := "ws" + strings.TrimPrefix(httpSrv.URL, "http") + "/rpc"

	origin := func(t *testing.T, header http.Header) string {
		t.Helper()
		transport, err := appwire.DialWebSocketWithHeaders(t.Context(), url, httpSrv.Client(), header)
		if err != nil {
			t.Fatalf("dial %s: %v", url, err)
		}
		client := appwire.NewClient(transport)
		client.Start(t.Context())
		t.Cleanup(func() { _ = client.Close() })
		mustInitializeHubClient(t, client)
		var out string
		if err := client.Request(t.Context(), "test/origin", struct{}{}, &out); err != nil {
			t.Fatalf("test/origin: %v", err)
		}
		return out
	}

	marked := http.Header{}
	marked.Set(bridgeOriginHeader, "1")
	if got := origin(t, marked); got != hostRoutingOriginBridge {
		t.Fatalf("bridge-marked request origin = %q, want %q", got, hostRoutingOriginBridge)
	}
	if got := origin(t, nil); got != "" {
		t.Fatalf("unmarked request origin = %q, want local (empty)", got)
	}
}

func TestRemoteOriginatedRequestStillReadsCachedSnapshotRows(t *testing.T) {
	cache := &hubcore.RemoteThreadCache{}
	cache.Store(remoteThreadSnapshotForTest([]appwire.Thread{{ID: "alpha-thread", Source: "m4"}}, true), nil)
	cfg := hubcore.WebConfig{
		RemoteHosts:       []hostreg.Host{{Name: "m4", SSH: "m4.example"}},
		RemoteThreadCache: cache,
		RemoteHostClient: func(context.Context, string) (*appwire.Client, error) {
			t.Error("the cached-state read reached the dialing connector")
			return nil, errUnexpectedRemoteContact
		},
	}
	web := &WebServer{cfg: cfg}

	rows := web.remoteThreadFetch(withHostRoutingOrigin(context.Background(), hostRoutingOriginBridge)).threads
	if len(rows) != 1 || rows[0].ID != "alpha-thread" {
		t.Fatalf("cached snapshot rows = %+v, want the cached host row", rows)
	}
}

var errUnexpectedRemoteContact = errors.New("unexpected remote contact")
