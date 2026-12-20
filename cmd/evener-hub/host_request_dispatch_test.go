package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/testwait"
)

// hostRequestDispatchHub serves a real hub RPC server whose one remote host,
// m4, answers through handle on a concurrent scriptedAdminRemote, and returns
// a client on it plus the remote's recorded calls.
func hostRequestDispatchHub(t *testing.T, handle func(method string, params json.RawMessage) hostAdminReply) (*appwire.Client, func() []hostAdminCall) {
	t.Helper()
	remote, calls, _ := scriptedAdminRemote(t, handle, true)
	sources, hosts := scriptedRemoteHost(t, remote, true)
	server := newHubAppServer(testWebConfig(t, hubcore.WebConfig{RemoteHostRegistry: hosts}), sources)
	wire := httptest.NewServer(http.HandlerFunc(server.ServeWebSocket))
	t.Cleanup(wire.Close)
	client := dialHubRPC(t, wire)
	t.Cleanup(func() { _ = client.Close() })
	mustInitializeHubClient(t, client)
	return client, calls
}

// forwardedCallSeen waits until the remote has received method.
func forwardedCallSeen(t *testing.T, calls func() []hostAdminCall, method string) {
	t.Helper()
	testwait.Until(t, "the remote to receive "+method, func() bool {
		return slices.ContainsFunc(calls(), func(call hostAdminCall) bool { return call.method == method })
	})
}

// remoteGate holds the scripted remote's answer to one method until opened,
// and returns open. Tests defer open: the hub's server shutdown waits for that
// held call, so a test that fails with it shut would hang its cleanup.
func remoteGate() (gate chan struct{}, open func()) {
	gate = make(chan struct{})
	return gate, sync.OnceFunc(func() { close(gate) })
}

func hostRequest(client *appwire.Client, method string) <-chan error {
	done := make(chan error, 1)
	go func() {
		var out json.RawMessage
		done <- client.Request(context.Background(), appwire.MethodEvenerHostRequest, appwire.HostRequestParams{Host: "m4", Method: method, Params: json.RawMessage(`{}`)}, &out)
	}()
	return done
}

// A forwarded read waits on a remote host (a plugin update check can take
// minutes); it must not hold the browser's later requests behind it.
func TestHostRequestSlowForwardedReadDoesNotHoldALaterThreadRead(t *testing.T) {
	gate, openGate := remoteGate()
	client, calls := hostRequestDispatchHub(t, func(method string, _ json.RawMessage) hostAdminReply {
		if method == appwire.MethodEvenerMarketplaceList {
			<-gate
		}
		return okReply()
	})
	defer openGate()
	read := hostRequest(client, appwire.MethodEvenerMarketplaceList)
	forwardedCallSeen(t, calls, appwire.MethodEvenerMarketplaceList)

	answered := make(chan struct{})
	go func() {
		_, _ = client.ThreadRead(context.Background(), appwire.ThreadReadParams{Ref: "local:th_1"})
		close(answered)
	}()
	select {
	case <-answered:
	case <-time.After(5 * time.Second):
		t.Fatal("a thread read waited behind a forwarded read the remote has not answered")
	}
	select {
	case err := <-read:
		t.Fatalf("the forwarded read answered before the remote did: %v", err)
	default:
	}
}

// A forwarded mutation never leaves the serial worker, checked through a
// signal that answers either way: with the connection's pool of admitted
// requests full of reads held at the remote, a request admitted to the pool
// is refused Unavailable at once, while one kept on the worker runs. So a
// mutation answering OK beside a full pool was not admitted.
func TestHostRequestForwardedMutationNeverTakesAReadSlot(t *testing.T) {
	gate, openGate := remoteGate()
	client, calls := hostRequestDispatchHub(t, func(method string, _ json.RawMessage) hostAdminReply {
		if method == appwire.MethodEvenerMarketplaceList {
			<-gate
		}
		return okReply()
	})
	defer openGate()
	heldReads := func() int {
		n := 0
		for _, call := range calls() {
			if call.method == appwire.MethodEvenerMarketplaceList {
				n++
			}
		}
		return n
	}
	// Send held reads one at a time until the pool refuses one, so the test
	// finds the pool's size rather than assuming it. This leans on nothing
	// between the hub and the remote capping concurrent forwarded calls below
	// the pool's size; one that did would stall a read here short of refusal.
	for i := 1; ; i++ {
		if i > 1000 {
			t.Fatal("the pool of admitted requests never filled")
		}
		done := hostRequest(client, appwire.MethodEvenerMarketplaceList)
		testwait.Until(t, "a forwarded read to reach the remote or be refused", func() bool {
			return len(done) > 0 || heldReads() == i
		})
		if len(done) == 0 {
			continue
		}
		var wireErr appwire.WireError
		if err := <-done; !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeUnavailable {
			t.Fatalf("read %d answered %v, want it held at the remote or refused Unavailable", i, err)
		}
		break
	}
	// A refusal with nothing held (an offline host, say) would leave the pool
	// empty, and the mutation below would run whatever its dispatch.
	if heldReads() == 0 {
		t.Fatal("the first forwarded read was refused, so the pool never held any")
	}
	if err := answerOf(t, hostRequest(client, appwire.MethodEvenerPluginEnable)); err != nil {
		t.Fatalf("a forwarded mutation beside a full pool answered %v, want it run on the serial worker", err)
	}
}

// answerOf waits for a forwarded request's answer.
func answerOf(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("a forwarded request never answered")
		return nil
	}
}

// forwardedHostRead admits only reads that are safe out of order:
// marketplace/refresh is retry-safe but writes the remote's clone, so it
// keeps its order against marketplace writes on the worker.
func TestForwardedHostReadAdmitsOnlyOrderFreeReads(t *testing.T) {
	forward := func(method string) json.RawMessage {
		params, _ := json.Marshal(appwire.HostRequestParams{Host: "m4", Method: method})
		return params
	}
	for _, tc := range []struct {
		method string
		params json.RawMessage
		want   bool
	}{
		{appwire.MethodEvenerHostRequest, forward(appwire.MethodEvenerPluginList), true},
		{appwire.MethodEvenerHostRequest, forward(appwire.MethodEvenerMarketplaceList), true},
		{appwire.MethodEvenerHostRequest, forward(appwire.MethodEvenerMarketplaceRefresh), false},
		{appwire.MethodEvenerHostRequest, forward(appwire.MethodEvenerPluginEnable), false},
		{appwire.MethodEvenerHostRequest, forward("evener/not/allowListed"), false},
		{appwire.MethodEvenerHostRequest, json.RawMessage(`{`), false},
		{appwire.MethodEvenerPluginList, forward(appwire.MethodEvenerPluginList), false},
		// Padding names the same host, so the same pool.
		{appwire.MethodEvenerHostRequest, json.RawMessage(`{"host":" m4\t","method":"` + appwire.MethodEvenerPluginList + `"}`), true},
		{appwire.MethodEvenerHostRequest, forward(appwire.MethodEvenerFilesSearch), true},
		{appwire.MethodEvenerHostRequest, forward(appwire.MethodEvenerMCPOverview), true},
		{appwire.MethodEvenerHostRequest, forward(appwire.MethodMCPServerOAuthLogin), false},
		{appwire.MethodEvenerHostRequest, forward(appwire.MethodMCPServerOAuthComplete), false},
		{appwire.MethodEvenerHostRequest, forward(appwire.MethodMCPServerOAuthLogout), false},
	} {
		pool, got := forwardedHostRead(tc.method, tc.params)
		if got != tc.want {
			t.Errorf("forwardedHostRead(%s, %s) = %v, want %v", tc.method, tc.params, got, tc.want)
		}
		// An admitted read waits in its target host's pool.
		if got && pool != "m4" {
			t.Errorf("forwardedHostRead(%s, %s) pool = %q, want the target host m4", tc.method, tc.params, pool)
		}
	}

	t.Run("concurrentForwardedRequest routes evener/files/search to target host or local pool", func(t *testing.T) {
		remoteParams, _ := json.Marshal(appwire.FilesSearchParams{Ref: "m4:0123", Query: "main"})
		pool, ok := concurrentForwardedRequest(appwire.MethodEvenerFilesSearch, remoteParams)
		if !ok || pool != "m4" {
			t.Fatalf("remote ref concurrentForwardedRequest = (%q, %v), want (%q, true)", pool, ok, "m4")
		}
		localParams, _ := json.Marshal(appwire.FilesSearchParams{Ref: "local:0123", Query: "main"})
		if pool, ok := concurrentForwardedRequest(appwire.MethodEvenerFilesSearch, localParams); !ok || pool != appwire.LocalSourceID {
			t.Fatalf("local ref concurrentForwardedRequest = (%q, %v), want (%q, true)", pool, ok, appwire.LocalSourceID)
		}
		cwdParams, _ := json.Marshal(appwire.FilesSearchParams{CWD: "/tmp", Query: "main"})
		if pool, ok := concurrentForwardedRequest(appwire.MethodEvenerFilesSearch, cwdParams); !ok || pool != appwire.LocalSourceID {
			t.Fatalf("local cwd concurrentForwardedRequest = (%q, %v), want (%q, true)", pool, ok, appwire.LocalSourceID)
		}
		bothParams, _ := json.Marshal(appwire.FilesSearchParams{Ref: "local:0123", CWD: "/tmp", Query: "main"})
		if pool, ok := concurrentForwardedRequest(appwire.MethodEvenerFilesSearch, bothParams); ok {
			t.Fatalf("both ref+cwd concurrentForwardedRequest = (%q, %v), want inline (false)", pool, ok)
		}
		invalidRefParams, _ := json.Marshal(appwire.FilesSearchParams{Ref: "not-a-ref", Query: "main"})
		if pool, ok := concurrentForwardedRequest(appwire.MethodEvenerFilesSearch, invalidRefParams); ok {
			t.Fatalf("invalid ref concurrentForwardedRequest = (%q, %v), want inline (false)", pool, ok)
		}
	})

	t.Run("concurrentForwardedRequest routes evener/thread/metadata/read to target host or local pool", func(t *testing.T) {
		remoteParams, _ := json.Marshal(appwire.ThreadMetadataReadParams{Ref: "m4:0123"})
		if pool, ok := concurrentForwardedRequest(appwire.MethodEvenerThreadMetadataRead, remoteParams); !ok || pool != "m4" {
			t.Fatalf("remote ref concurrentForwardedRequest = (%q, %v), want (%q, true)", pool, ok, "m4")
		}
		trimmedParams, _ := json.Marshal(appwire.ThreadMetadataReadParams{Ref: " m4:0123\t"})
		if pool, ok := concurrentForwardedRequest(appwire.MethodEvenerThreadMetadataRead, trimmedParams); !ok || pool != "m4" {
			t.Fatalf("trimmed remote ref concurrentForwardedRequest = (%q, %v), want (%q, true)", pool, ok, "m4")
		}
		localParams, _ := json.Marshal(appwire.ThreadMetadataReadParams{Ref: "local:0123"})
		if pool, ok := concurrentForwardedRequest(appwire.MethodEvenerThreadMetadataRead, localParams); !ok || pool != appwire.LocalSourceID {
			t.Fatalf("local ref concurrentForwardedRequest = (%q, %v), want (%q, true)", pool, ok, appwire.LocalSourceID)
		}
		emptyRefParams, _ := json.Marshal(appwire.ThreadMetadataReadParams{Ref: ""})
		if pool, ok := concurrentForwardedRequest(appwire.MethodEvenerThreadMetadataRead, emptyRefParams); ok {
			t.Fatalf("empty ref concurrentForwardedRequest = (%q, %v), want inline (false)", pool, ok)
		}
		invalidRefParams, _ := json.Marshal(appwire.ThreadMetadataReadParams{Ref: "not-a-ref"})
		if pool, ok := concurrentForwardedRequest(appwire.MethodEvenerThreadMetadataRead, invalidRefParams); ok {
			t.Fatalf("invalid ref concurrentForwardedRequest = (%q, %v), want inline (false)", pool, ok)
		}
		if pool, ok := concurrentForwardedRequest(appwire.MethodEvenerThreadMetadataRead, json.RawMessage(`{`)); ok {
			t.Fatalf("malformed json concurrentForwardedRequest = (%q, %v), want inline (false)", pool, ok)
		}
	})
}

// TestHostRequestDispatchMCPOAuthMethodsAndAllowList drives the proxy through
// a real hub RPC connection: the four MCP OAuth methods reach the selected
// remote host with their params intact, while methods outside the allow-list
// are refused before any remote call.
func TestHostRequestDispatchMCPOAuthMethodsAndAllowList(t *testing.T) {
	t.Parallel()
	client, calls := hostRequestDispatchHub(t, func(method string, _ json.RawMessage) hostAdminReply {
		return hostAdminReply{result: map[string]any{"forwarded": method}}
	})
	mcpMethods := []string{
		appwire.MethodEvenerMCPOverview,
		appwire.MethodMCPServerOAuthLogin,
		appwire.MethodMCPServerOAuthComplete,
		appwire.MethodMCPServerOAuthLogout,
	}
	for _, method := range mcpMethods {
		params, err := json.Marshal(map[string]string{"requested": method})
		if err != nil {
			t.Fatalf("marshal params for %s: %v", method, err)
		}
		var out json.RawMessage
		if err := client.Request(context.Background(), appwire.MethodEvenerHostRequest, appwire.HostRequestParams{
			Host:   "m4",
			Method: method,
			Params: params,
		}, &out); err != nil {
			t.Errorf("forwarded %s: %v", method, err)
			continue
		}
		var got struct {
			Forwarded string `json:"forwarded"`
		}
		if err := json.Unmarshal(out, &got); err != nil {
			t.Errorf("decode %s result %s: %v", method, out, err)
			continue
		}
		if got.Forwarded != method {
			t.Errorf("%s result = %+v, want the remote's answer for %s", method, got, method)
		}
	}
	forwarded := calls()
	for _, method := range mcpMethods {
		index := slices.IndexFunc(forwarded, func(call hostAdminCall) bool { return call.method == method })
		if index < 0 {
			t.Errorf("remote host never received forwarded method %s", method)
			continue
		}
		var params map[string]string
		if err := json.Unmarshal(forwarded[index].params, &params); err != nil {
			t.Errorf("forwarded %s params %s: %v", method, forwarded[index].params, err)
			continue
		}
		if params["requested"] != method {
			t.Errorf("forwarded %s params = %v, want requested=%s", method, params, method)
		}
	}

	before := len(calls())
	for _, method := range []string{
		"evener/settings/overview",
		"evener/mcp/not-allow-listed",
	} {
		var out json.RawMessage
		err := client.Request(context.Background(), appwire.MethodEvenerHostRequest, appwire.HostRequestParams{
			Host:   "m4",
			Method: method,
		}, &out)
		assertWireCode(t, err, appwire.CodeInvalidParams)
	}
	if after := len(calls()); after != before {
		t.Errorf("unlisted methods reached the remote host (%d calls, want %d)", after-before, 0)
	}
}

// Stalled metadata previews against an unresponsive SSH host must fill only
// that host's ConcurrentRequest pool and fail fast with Unavailable rather than
// parking the connection's serial worker behind slowReadSlots. Healthy local
// metadata previews and inline requests on the same socket continue to answer.
func TestThreadMetadataReadStalledPeerReturnsUnavailableWithoutBlockingHealthyRequests(t *testing.T) {
	gate, openGate := remoteGate()
	defer openGate()

	const localID = "02wMz5Txv5aIxgf9yMeta6"
	const localRef = "local:" + localID
	localCfg, _ := seedPastMetadataSession(t, localID)

	remote, calls, _ := scriptedAdminRemote(t, func(method string, _ json.RawMessage) hostAdminReply {
		if method == appwire.MethodEvenerThreadMetadataRead {
			<-gate
			return hostAdminReply{result: appwire.ThreadReadResponse{Thread: appwire.Thread{ID: "stalled"}}}
		}
		return okReply()
	}, true)
	sources, hosts := scriptedRemoteHost(t, remote, true)
	localCfg.RemoteHostRegistry = hosts
	server := newHubAppServer(testWebConfig(t, localCfg), sources)
	wire := httptest.NewServer(http.HandlerFunc(server.ServeWebSocket))
	t.Cleanup(wire.Close)
	client := dialHubRPC(t, wire)
	t.Cleanup(func() { _ = client.Close() })
	mustInitializeHubClient(t, client)

	heldReads := func() int {
		n := 0
		for _, call := range calls() {
			if call.method == appwire.MethodEvenerThreadMetadataRead {
				n++
			}
		}
		return n
	}

	requestMetadata := func(ref string) <-chan error {
		done := make(chan error, 1)
		go func() {
			var resp appwire.ThreadReadResponse
			done <- client.Request(context.Background(), appwire.MethodEvenerThreadMetadataRead, appwire.ThreadMetadataReadParams{Ref: ref}, &resp)
		}()
		return done
	}

	for i := 1; ; i++ {
		if i > 1000 {
			t.Fatal("stalled peer metadata pool never filled")
		}
		done := requestMetadata(fmt.Sprintf("m4:stalled_%d", i))
		testwait.Until(t, "metadata read to reach stalled peer or return Unavailable", func() bool {
			return len(done) > 0 || heldReads() == i
		})
		if len(done) == 0 {
			continue
		}
		var wireErr appwire.WireError
		if err := <-done; !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeUnavailable {
			t.Fatalf("overflow metadata read %d answered %v, want Unavailable", i, err)
		}
		break
	}
	if heldReads() == 0 {
		t.Fatal("first metadata read was refused before reaching the stalled peer")
	}

	// A healthy local metadata preview uses its own pool and answers immediately.
	if err := answerOf(t, requestMetadata(localRef)); err != nil {
		t.Fatalf("healthy local metadata read while peer pool is full: %v", err)
	}
	// An inline serial-worker request also answers immediately.
	if err := answerOf(t, hostRequest(client, appwire.MethodEvenerPluginEnable)); err != nil {
		t.Fatalf("inline request while peer metadata pool is full: %v", err)
	}
}
