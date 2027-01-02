package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/testwait"
)

// TestHostAdminFanOutStopsWhenServerShutdown pins round eight's lifecycle
// finding end to end: the fan-out's context is the RPC server's own lifetime
// handle, so shutting the server down releases the fan-out's subscription and
// stops its worker. Server recreation is the case that matters — a hub server
// rebuilt in-process over the same source registry must not end up with the
// previous server's fan-out still subscribed beside its own, retaining the old
// server's sources and relaying every host notification twice.
func TestHostAdminFanOutStopsWhenServerShutdown(t *testing.T) {
	client, _, _ := newScriptedAdminClient(t, func(string, json.RawMessage) hostAdminReply {
		return okReply()
	})
	source := appsource.NewRemoteHubSource("m4", nil, func(context.Context, string) (*appwire.Client, error) {
		return client, nil
	})
	source.SetHostOnline(func() bool { return true })
	sources := appsource.NewRegistry()
	sources.Add(source)
	cfg := hubcore.WebConfig{
		HubStateRoot: t.TempDir(),
		RemoteHosts:  []hostreg.Host{{Name: "m4", SSH: "m4.example"}},
	}

	server := newHubAppServer(cfg, sources)
	waitForHostNotificationSubscribers(t, source, 1, "the fan-out never subscribed to the remote host")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	select {
	case <-server.Lifetime().Done():
	default:
		t.Fatal("the server lifetime handle is still open after Shutdown; a fan-out bound to it has nothing to stop on")
	}
	waitForHostNotificationSubscribers(t, source, 0,
		"the fan-out stayed subscribed after its server was shut down")

	// Recreation: the replacement server must own the only fan-out. With the
	// old worker still alive this count reaches 2, which is exactly the
	// duplicate-notification leak this binding exists to prevent.
	replacement := newHubAppServer(cfg, sources)
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		_ = replacement.Shutdown(cleanupCtx)
	})
	waitForHostNotificationSubscribers(t, source, 1,
		"the replacement server's fan-out is not the only host-notification subscriber")
}

// TestHostAdminFanOutStopsBeforeItsTransportCloses pins the two lifecycle
// properties round eight's finding depends on, in the order the hub's own defer
// stack produces: the AppWire server is drained unconditionally (main.go,
// registered after the SSH manager's teardown so it runs first), and only then
// does the SSH manager close the channels the fan-out was reading from.
//
// The first property is what stops the fan-out: a shut-down server cancels its
// lifetime, the fan-out's subscription is released while the transport is still
// open, and the goroutine ends. The second checks that the teardown that follows
// cannot resurrect it — a fan-out that outlived the close would re-dial a dead
// channel on its next retry, which is exactly the leak this binding exists to
// prevent. A second Shutdown is safe: the tracing drain and any embedder that
// already drained the server call it again.
func TestHostAdminFanOutStopsBeforeItsTransportCloses(t *testing.T) {
	client, _, _ := newScriptedAdminClient(t, func(string, json.RawMessage) hostAdminReply {
		return okReply()
	})
	var connects atomic.Int64
	source := appsource.NewRemoteHubSource("m4", nil, func(context.Context, string) (*appwire.Client, error) {
		connects.Add(1)
		return client, nil
	})
	source.SetHostOnline(func() bool { return true })
	sources := appsource.NewRegistry()
	sources.Add(source)
	cfg := hubcore.WebConfig{
		HubStateRoot: t.TempDir(),
		RemoteHosts:  []hostreg.Host{{Name: "m4", SSH: "m4.example"}},
	}

	server := newHubAppServer(cfg, sources)
	waitForHostNotificationSubscribers(t, source, 1, "the fan-out never subscribed to the remote host")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	// Released while the transport is still open, and therefore before the close
	// below can race it.
	waitForHostNotificationSubscribers(t, source, 0,
		"the fan-out stayed subscribed across the server's shutdown")

	// The SSH manager's half of the teardown: closing the channel the fan-out
	// was reading from must not bring it back. A leaked fan-out would notice the
	// closed subscription, wait out its backoff, and re-dial through the
	// connector — so the assertion is on the connector count, sampled after a
	// full retry interval.
	_ = client.Close()
	before := connects.Load()
	time.Sleep(2 * time.Second)
	if got := connects.Load(); got != before {
		t.Fatalf("the fan-out re-dialled a closed channel after shutdown: connector calls = %d, want %d", got, before)
	}
	waitForHostNotificationSubscribers(t, source, 0,
		"a fan-out re-subscribed to the source after the server was shut down")

	if err := server.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}
}

// waitForHostNotificationSubscribers waits for the source's host-level
// subscriber count to reach want, failing with why, when given, after a
// bounded wait.
func waitForHostNotificationSubscribers(t *testing.T, source *appsource.RemoteHubSource, want int, why string) {
	t.Helper()
	testwait.UntilSeen(t, fmt.Sprintf("the host-notification subscriber count to reach %d", want), func() (bool, string) {
		got := source.HostNotificationSubscribers()
		seen := fmt.Sprintf("subscribers = %d, want %d", got, want)
		if why != "" {
			seen = why + ": " + seen
		}
		return got == want, seen
	})
}
