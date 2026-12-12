package hub

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/appwire/appwiretest"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

// recordingStartSource records the wire params it was asked to start, and how
// many starts it was asked for, so a test can prove a refused request never
// reached the source.
type recordingStartSource struct {
	*scriptedAppSource
	gotParams  appwire.ThreadStartParams
	startCalls int
}

func (s *recordingStartSource) StartThread(_ context.Context, params appwire.ThreadStartParams) (appwire.ThreadStartResponse, error) {
	s.startCalls++
	s.gotParams = params
	return appwire.ThreadStartResponse{Thread: appwire.Thread{ID: "spawned-" + s.ID(), Source: s.ID()}}, nil
}

// Only the normalized Source selects the destination.
func TestHubThreadStartRoutesExplicitSource(t *testing.T) {
	sources := appsource.NewRegistry()
	source := &recordingStartSource{scriptedAppSource: &scriptedAppSource{id: "remote-a"}}
	sources.Add(source)

	resp, err := hubThreadStart(t.Context(), hubcore.WebConfig{}, sources, appwire.ThreadStartParams{
		Source:  "  remote-a  ",
		Harness: "evener",
		CWD:     "/tmp",
	})
	if err != nil {
		t.Fatalf("hubThreadStart: %v", err)
	}
	if resp.Thread.ID != "spawned-remote-a" {
		t.Fatalf("thread = %+v, want the remote source's thread", resp.Thread)
	}
	if got := source.gotParams.Source; got != "remote-a" {
		t.Fatalf("forwarded params.Source = %q, want the trimmed routing value", got)
	}
}

// TestHubThreadStartUnknownSourceUnavailable covers the existing error shape for
// an unavailable non-local source.
func TestHubThreadStartUnknownSourceUnavailable(t *testing.T) {
	_, err := hubThreadStart(t.Context(), hubcore.WebConfig{}, appsource.NewRegistry(), appwire.ThreadStartParams{Source: "missing"})
	if err == nil {
		t.Fatal("hubThreadStart accepted an unknown source")
	}
	wire := requireWireError(t, err, appwire.CodeUnavailable)
	if wire.Message != "spawn source is not available: missing" {
		t.Fatalf("message = %q, want the existing unavailable shape", wire.Message)
	}
}

// TestHubThreadStartEmptySourceDefaultsLocal covers the empty case: with no
// Source (and no harness route) thread/start takes the local spawn path instead
// of a source lookup. A nil Spawner is the observable local-path sentinel.
func TestHubThreadStartEmptySourceDefaultsLocal(t *testing.T) {
	for name, params := range map[string]appwire.ThreadStartParams{
		"empty":        {},
		"whitespace":   {Source: "   "},
		"explicit-loc": {Source: "local"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := hubThreadStart(t.Context(), hubcore.WebConfig{}, appsource.NewRegistry(), params)
			if !errors.Is(err, errSpawnerNotConfigured) {
				t.Fatalf("err = %v, want local spawner path (spawner not configured)", err)
			}
		})
	}
}

// A runtime never selects a host, including when the two share a name.
func TestHubThreadStartHarnessNeverRoutesToHost(t *testing.T) {
	sources := appsource.NewRegistry()
	named := &recordingStartSource{scriptedAppSource: &scriptedAppSource{id: "remote-a"}}
	target := &recordingStartSource{scriptedAppSource: &scriptedAppSource{id: "remote-b"}}
	sources.Add(named)
	sources.Add(target)
	_, err := hubThreadStart(t.Context(), hubcore.WebConfig{}, sources, appwire.ThreadStartParams{Harness: "remote-a"})
	if !errors.Is(err, errSpawnerNotConfigured) || named.startCalls != 0 {
		t.Fatalf("local resolution: %v, host starts %d", err, named.startCalls)
	}
	_, err = hubThreadStart(t.Context(), hubcore.WebConfig{}, sources, appwire.ThreadStartParams{Source: "remote-b", Harness: "remote-a"})
	if err != nil || target.gotParams.Harness != "remote-a" || named.startCalls != 0 {
		t.Fatalf("forwarded %+v, err %v", target.gotParams, err)
	}
}

// A request received from a peer cannot take a second hop.
func TestHubThreadStartRefusesRemoteOriginatedHostRouting(t *testing.T) {
	remoteOrigin := withHostRoutingOrigin(context.Background(), hostRoutingOriginBridge)

	for name, params := range map[string]appwire.ThreadStartParams{
		"explicit Source": {Source: "remote-a", CWD: "/tmp"},
	} {
		t.Run("refuses "+name, func(t *testing.T) {
			sources := appsource.NewRegistry()
			source := &recordingStartSource{scriptedAppSource: &scriptedAppSource{id: "remote-a"}}
			sources.Add(source)

			_, err := hubThreadStart(remoteOrigin, hubcore.WebConfig{}, sources, params)
			assertWireCode(t, err, appwire.CodeInvalidParams)
			if !strings.Contains(err.Error(), hostRoutingOriginBridge) {
				t.Fatalf("refusal %q does not name the origin %q", err, hostRoutingOriginBridge)
			}
			if source.startCalls != 0 {
				t.Fatalf("remote-originated spawn was routed to another source (%d StartThread calls), want a refusal", source.startCalls)
			}
		})
	}

	t.Run("a runtime named after a configured host stays local", func(t *testing.T) {
		sources := appsource.NewRegistry()
		source := &recordingStartSource{scriptedAppSource: &scriptedAppSource{id: "remote-a"}}
		sources.Add(source)

		_, err := hubThreadStart(remoteOrigin, hubcore.WebConfig{}, sources, appwire.ThreadStartParams{Harness: "remote-a", CWD: "/tmp"})
		if !errors.Is(err, errSpawnerNotConfigured) {
			t.Fatalf("expected local spawner only: %v", err)
		}
		if source.startCalls != 0 {
			t.Fatalf("remote-originated spawn was routed to another source (%d StartThread calls), want a refusal", source.startCalls)
		}
	})

	t.Run("local resolution still spawns locally", func(t *testing.T) {
		_, err := hubThreadStart(remoteOrigin, hubcore.WebConfig{}, appsource.NewRegistry(), appwire.ThreadStartParams{Source: "local", CWD: "/tmp"})
		if !errors.Is(err, errSpawnerNotConfigured) {
			t.Fatalf("err = %v, want the local spawner path", err)
		}
	})

	t.Run("local-originated request still routes", func(t *testing.T) {
		sources := appsource.NewRegistry()
		source := &recordingStartSource{scriptedAppSource: &scriptedAppSource{id: "remote-a"}}
		sources.Add(source)
		if _, err := hubThreadStart(t.Context(), hubcore.WebConfig{}, sources, appwire.ThreadStartParams{Source: "remote-a", CWD: "/tmp"}); err != nil {
			t.Fatalf("local-originated spawn: %v", err)
		}
		if source.startCalls != 1 {
			t.Fatalf("local-originated spawn calls = %d, want 1", source.startCalls)
		}
	})
}

// TestHubRPCThreadStartRefusesBridgeOriginatedFanOut drives the recipient-side
// refusal through the real /rpc edge: a connection presenting the cooperative
// bridge marker is stamped remote-originated (web.go), and its thread/start
// naming a configured host is refused typed before any source is called. The
// identical request on an unmarked (local) connection still routes.
func TestHubRPCThreadStartRefusesBridgeOriginatedFanOut(t *testing.T) {
	source := &recordingStartSource{scriptedAppSource: &scriptedAppSource{id: "remote-a"}}
	srv := newWebSourceTestServer(t, source)

	dial := func(t *testing.T, header http.Header) *appwire.Client {
		t.Helper()
		transport, err := appwire.DialWebSocketWithHeaders(t.Context(), "ws"+strings.TrimPrefix(srv.URL, "http")+"/rpc", srv.Client(), header)
		if err != nil {
			t.Fatalf("dial hub rpc: %v", err)
		}
		client := appwire.NewClient(transport)
		client.Start(t.Context())
		t.Cleanup(func() { _ = client.Close() })
		mustInitializeHubClient(t, client)
		return client
	}

	bridged := http.Header{}
	bridged.Set(bridgeOriginHeader, "1")
	_, err := appwiretest.ThreadStart(t.Context(), dial(t, bridged), appwire.ThreadStartParams{Source: "remote-a", CWD: "/tmp"})
	assertWireCode(t, err, appwire.CodeInvalidParams)
	if !strings.Contains(err.Error(), hostRoutingOriginBridge) {
		t.Fatalf("refusal %q does not name the origin %q", err, hostRoutingOriginBridge)
	}
	if source.startCalls != 0 {
		t.Fatalf("bridge-originated spawn reached the host source (%d StartThread calls), want a refusal", source.startCalls)
	}

	if _, err := appwiretest.ThreadStart(t.Context(), dial(t, nil), appwire.ThreadStartParams{Source: "remote-a", CWD: "/tmp"}); err != nil {
		t.Fatalf("local-originated thread/start: %v", err)
	}
	if source.startCalls != 1 {
		t.Fatalf("local-originated spawn calls = %d, want 1", source.startCalls)
	}
}
