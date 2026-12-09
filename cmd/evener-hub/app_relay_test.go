package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/rendezvous"
)

// newRelayTestServer serves a hub app server over the given source on a
// fresh httptest WebSocket server, closed at test end.
func newRelayTestServer(t *testing.T, source appsource.Source) *httptest.Server {
	t.Helper()
	sources := appsource.NewRegistry()
	sources.Add(source)
	appServer := newHubAppServer(testWebConfig(t, hubcore.WebConfig{}), sources)
	hub := httptest.NewServer(http.HandlerFunc(appServer.ServeWebSocket))
	t.Cleanup(hub.Close)
	return hub
}

func TestHubAtomicRejoinUsesRelaySessionRead(t *testing.T) {
	thread := appwire.Thread{
		ID:        "thread-atomic",
		SessionID: "thread-atomic",
		Source:    "local",
		Evener:    appwire.EvenerThread{Ref: "local:thread-atomic"},
	}
	handoff := &recordingRelayHandoff{
		committed: make(chan struct{}),
		aborted:   make(chan struct{}),
	}
	lease := &scriptedRelaySessionLease{
		readResult: appsource.RelayReadResult{
			Response: appwire.ThreadReadResponse{Thread: thread},
			Handoff:  handoff,
		},
		deliveries: make(chan appsource.RelayDelivery),
	}
	source := &relaySessionTestSource{
		thread: thread,
		lease:  lease,
	}

	hub := newRelayTestServer(t, source)

	client := dialHubRPCInitialized(t, hub)
	response, err := client.ThreadRead(context.Background(), appwire.ThreadReadParams{
		Ref:       thread.Evener.Ref,
		Subscribe: true,
	})
	if err != nil {
		t.Fatalf("ThreadRead: %v", err)
	}
	if response.Thread.ID != thread.ID {
		t.Fatalf("thread ID = %q, want %q", response.Thread.ID, thread.ID)
	}
	if got := source.legacyReadCallCount(); got != 0 {
		t.Fatalf("legacy ReadThread calls = %d, want no second upstream connection", got)
	}
	if got := lease.readCallCount(); got != 1 {
		t.Fatalf("RelaySession Read calls = %d, want 1", got)
	}
	if got := lease.listenCallCount(); got != 1 {
		t.Fatalf("RelaySession Listen calls = %d, want 1 Hub downstream owner", got)
	}
	// The hub commits the handoff after the response enters the connection's
	// send queue, so this goroutine can get here before Commit runs (the same
	// scheduling race the relay retry tests in app_rpc_relay_recovery_test.go hit on a starved runner).
	select {
	case <-handoff.committed:
	case <-time.After(time.Second):
		t.Fatal("relay handoff was not committed after the thread/read response entered the downstream queue")
	}
	select {
	case <-handoff.aborted:
		t.Fatal("committed relay handoff was also aborted")
	default:
	}
}

// TestHubRelayEndsWithItsServer pins who owns a relay: the AppWire server
// that serves it. A relay outlives the thread/read that started it, but
// Shutdown cancels the server's Lifetime, and a relay that ignored it kept
// dialing its source until an idle tick happened to find no subscribers —
// forever, for a subscriber the shutdown never unregisters. The idle interval
// is an hour here so the only thing that can end the relay is the shutdown.
func TestHubRelayEndsWithItsServer(t *testing.T) {
	previousInterval := hubRelayIdleInterval
	hubRelayIdleInterval = time.Hour
	t.Cleanup(func() { hubRelayIdleInterval = previousInterval })

	thread := appwire.Thread{ID: "thread", SessionID: "session", Source: "remote", Evener: appwire.EvenerThread{Ref: "remote:thread"}}
	source := &exactRPCSource{scriptedAppSource: &scriptedAppSource{id: "remote", thread: thread}, canceled: make(chan struct{})}
	sources := appsource.NewRegistry()
	sources.Add(source)
	var relays *hubRelay
	observeHubRelay = func(got *hubRelay) { relays = got }
	server := newHubAppServer(hubcore.WebConfig{HubStateRoot: t.TempDir()}, sources)
	observeHubRelay = nil
	seedSubscription(t, server, "remote:thread")
	if err := relays.startRelay(context.Background(), source, appwire.ThreadReadParams{}, thread); err != nil {
		t.Fatalf("startRelay: %v", err)
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	select {
	case <-source.canceled:
	case <-time.After(time.Second):
		t.Fatal("the relay's source subscription outlived its server's Shutdown")
	}
}

// TestHubRelayInitialSubscribeEndsWithItsServer covers the window before the
// relay is established: the starting request's cancellation is detached from
// the relay, so a Shutdown that lands while the first SubscribeThread is still
// blocked must cancel that subscribe itself, and the relay must end instead of
// going on to start a supervisor.
func TestHubRelayInitialSubscribeEndsWithItsServer(t *testing.T) {
	previousInterval := hubRelayIdleInterval
	hubRelayIdleInterval = time.Hour
	t.Cleanup(func() { hubRelayIdleInterval = previousInterval })

	thread := appwire.Thread{ID: "thread", SessionID: "session", Source: "remote", Evener: appwire.EvenerThread{Ref: "remote:thread"}}
	source := &exactRPCSource{
		scriptedAppSource: &scriptedAppSource{id: "remote", thread: thread},
		started:           make(chan struct{}, 1),
		release:           make(chan struct{}),
	}
	sources := appsource.NewRegistry()
	sources.Add(source)
	var relays *hubRelay
	observeHubRelay = func(got *hubRelay) { relays = got }
	server := newHubAppServer(hubcore.WebConfig{HubStateRoot: t.TempDir()}, sources)
	observeHubRelay = nil
	seedSubscription(t, server, "remote:thread")
	started := make(chan error, 1)
	go func() {
		started <- relays.startRelay(context.Background(), source, appwire.ThreadReadParams{}, thread)
	}()
	<-source.started // the initial subscribe is blocked until release or cancellation

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	select {
	case err := <-started:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("startRelay after Shutdown = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		close(source.release)
		t.Fatal("the relay's initial subscribe outlived its server's Shutdown")
	}
}

// TestHubRelayCanonicalEndsWithItsServer is TestHubRelayEndsWithItsServer
// for a RelaySession source, whose relay is a canonical fan-out rather than a
// per-key supervisor.
func TestHubRelayCanonicalEndsWithItsServer(t *testing.T) {
	previousInterval := hubRelayIdleInterval
	hubRelayIdleInterval = time.Hour
	t.Cleanup(func() { hubRelayIdleInterval = previousInterval })

	const rootRef = "local:canonical-root"
	leaseClosed := make(chan struct{})
	lease := &scriptedRelaySessionLease{
		readResult: appsource.RelayReadResult{
			Response: appwire.ThreadReadResponse{Thread: appwire.Thread{
				ID: "canonical-root", Source: "local",
				Evener: appwire.EvenerThread{Ref: rootRef},
			}},
			Handoff: &guardedRelayHandoff{prepareAllowed: true, commitAllowed: true},
		},
		deliveries: make(chan appsource.RelayDelivery),
		closeHook:  func() { close(leaseClosed) },
	}
	source := &relaySessionTestSource{
		lease: lease,
		resolveRelay: func(appwire.ThreadReadParams) (appwire.Ref, error) {
			return appwire.ParseRef(rootRef)
		},
	}
	sources := appsource.NewRegistry()
	sources.Add(source)
	appServer := newHubAppServer(testWebConfig(t, hubcore.WebConfig{}), sources)
	hub := httptest.NewServer(http.HandlerFunc(appServer.ServeWebSocket))
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)
	if _, err := client.ThreadRead(context.Background(), appwire.ThreadReadParams{Ref: rootRef, Subscribe: true}); err != nil {
		t.Fatalf("ThreadRead: %v", err)
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := appServer.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	select {
	case <-leaseClosed:
	case <-time.After(time.Second):
		t.Fatal("the canonical relay's RelaySession lease outlived its server's Shutdown")
	}
}

func TestHubRelayCanonicalIdleRetiresChildBeforeRoot(t *testing.T) {
	previousInterval := hubRelayIdleInterval
	hubRelayIdleInterval = time.Millisecond
	t.Cleanup(func() { hubRelayIdleInterval = previousInterval })

	const (
		rootRef  = "local:canonical-root"
		childRef = "local:canonical-child"
	)
	deliveries := make(chan appsource.RelayDelivery)
	leaseClosed := make(chan struct{})
	lease := &scriptedRelaySessionLease{
		readFunc: func(params appwire.ThreadReadParams) (appsource.RelayReadResult, error) {
			ref, err := appwire.ParseRef(params.Ref)
			if err != nil {
				return appsource.RelayReadResult{}, err
			}
			return appsource.RelayReadResult{
				Response: appwire.ThreadReadResponse{Thread: appwire.Thread{
					ID: ref.ThreadID, Source: ref.SourceID,
					Evener: appwire.EvenerThread{Ref: params.Ref},
				}},
				Handoff: &guardedRelayHandoff{prepareAllowed: true, commitAllowed: true},
			}, nil
		},
		deliveries: deliveries,
		closeHook:  func() { close(leaseClosed) },
	}
	source := &relaySessionTestSource{
		lease: lease,
		resolveRelay: func(appwire.ThreadReadParams) (appwire.Ref, error) {
			return appwire.ParseRef(rootRef)
		},
	}
	sources := appsource.NewRegistry()
	sources.Add(source)
	idleDeletes := make(chan string, 2)
	appServer := newHubAppServer(testWebConfig(t, hubcore.WebConfig{
		RelayHooks: hubcore.RelayLifecycleHooks{
			AfterIdleDelete: func(threadID string) { idleDeletes <- threadID },
		},
	}), sources)
	hub := httptest.NewServer(http.HandlerFunc(appServer.ServeWebSocket))
	defer hub.Close()

	root := dialHubRPC(t, hub)
	defer root.Close()
	child := dialHubRPC(t, hub)
	defer child.Close()
	for _, client := range []*appwire.Client{root, child} {
		mustInitializeHubClient(t, client)
	}
	if _, err := root.ThreadRead(context.Background(), appwire.ThreadReadParams{Ref: rootRef, Subscribe: true}); err != nil {
		t.Fatalf("root ThreadRead: %v", err)
	}
	if _, err := child.ThreadRead(context.Background(), appwire.ThreadReadParams{Ref: childRef, Subscribe: true}); err != nil {
		t.Fatalf("child ThreadRead: %v", err)
	}
	if got := lease.listenCallCount(); got != 1 {
		t.Fatalf("RelaySession Listen calls = %d, want one canonical listener", got)
	}

	if _, err := child.ThreadUnsubscribe(context.Background(), appwire.ThreadUnsubscribeParams{Ref: childRef}); err != nil {
		t.Fatalf("child ThreadUnsubscribe: %v", err)
	}
	select {
	case <-idleDeletes:
	case <-time.After(time.Second):
		t.Fatal("inactive child relay key was not retired while the root remained subscribed")
	}
	if got := lease.closeCallCount(); got != 0 {
		t.Fatalf("lease closes after child retirement = %d, want 0 while root remains", got)
	}

	childAck := make(chan struct{})
	deliveries <- appsource.RelayDelivery{
		Notification: appwire.Notification{
			Method: appwire.NotifyOverlayDelta,
			Params: testRawJSON(t, appwire.OverlayDeltaParams{
				Ref: childRef, ThreadID: "canonical-child", Delta: "stale",
			}),
		},
		Acknowledge: func() { close(childAck) },
	}
	<-childAck
	select {
	case notification := <-child.Notifications():
		t.Fatalf("retired child route delivered notification %+v", notification)
	default:
	}

	rootAck := make(chan struct{})
	deliveries <- appsource.RelayDelivery{
		Notification: appwire.Notification{
			Method: appwire.NotifyOverlayDelta,
			Params: testRawJSON(t, appwire.OverlayDeltaParams{
				Ref: rootRef, ThreadID: "canonical-root", Delta: "live",
			}),
		},
		Acknowledge: func() { close(rootAck) },
	}
	if got := <-root.Notifications(); got.Method != appwire.NotifyOverlayDelta {
		t.Fatalf("root notification method = %q, want %q", got.Method, appwire.NotifyOverlayDelta)
	}
	<-rootAck

	if _, err := root.ThreadUnsubscribe(context.Background(), appwire.ThreadUnsubscribeParams{Ref: rootRef}); err != nil {
		t.Fatalf("root ThreadUnsubscribe: %v", err)
	}
	select {
	case <-idleDeletes:
	case <-time.After(time.Second):
		t.Fatal("final relay key was not retired")
	}
	select {
	case <-leaseClosed:
	case <-time.After(time.Second):
		t.Fatal("final relay key retirement did not close its canonical lease")
	}
	if got := lease.closeCallCount(); got != 1 {
		t.Fatalf("final lease closes = %d, want exactly 1", got)
	}
}

func TestHubRelayReconnectRoutesOneResyncThroughCanonicalListener(t *testing.T) {
	const (
		rootRef  = "local:reconnect-root"
		childRef = "local:reconnect-child"
	)
	deliveries := make(chan appsource.RelayDelivery)
	lease := &scriptedRelaySessionLease{
		readFunc: func(params appwire.ThreadReadParams) (appsource.RelayReadResult, error) {
			ref, err := appwire.ParseRef(params.Ref)
			if err != nil {
				return appsource.RelayReadResult{}, err
			}
			return appsource.RelayReadResult{
				Response: appwire.ThreadReadResponse{Thread: appwire.Thread{
					ID: ref.ThreadID, Source: ref.SourceID,
					Evener: appwire.EvenerThread{Ref: params.Ref},
				}},
				Handoff: &guardedRelayHandoff{prepareAllowed: true, commitAllowed: true},
			}, nil
		},
		deliveries: deliveries,
	}
	source := &relaySessionTestSource{
		lease: lease,
		resolveRelay: func(appwire.ThreadReadParams) (appwire.Ref, error) {
			return appwire.ParseRef(rootRef)
		},
	}
	hub := newRelayTestServer(t, source)
	root := dialHubRPC(t, hub)
	defer root.Close()
	child := dialHubRPC(t, hub)
	defer child.Close()
	for _, client := range []*appwire.Client{root, child} {
		mustInitializeHubClient(t, client)
	}
	if _, err := root.ThreadRead(context.Background(), appwire.ThreadReadParams{Ref: rootRef, Subscribe: true}); err != nil {
		t.Fatalf("root ThreadRead: %v", err)
	}
	if _, err := child.ThreadRead(context.Background(), appwire.ThreadReadParams{Ref: childRef, Subscribe: true}); err != nil {
		t.Fatalf("child ThreadRead: %v", err)
	}

	acknowledged := make(chan struct{})
	deliveries <- appsource.RelayDelivery{
		Notification: *appwire.NotificationMessage(appwire.NotifyEvenerThreadResync, appwire.ThreadResyncParams{
			Ref: rootRef,
		}).Notification,
		Acknowledge: func() { close(acknowledged) },
	}
	got := <-root.Notifications()
	if got.Method != appwire.NotifyEvenerThreadResync {
		t.Fatalf("root recovery method = %q, want %q", got.Method, appwire.NotifyEvenerThreadResync)
	}
	var params appwire.ThreadResyncParams
	if err := json.Unmarshal(got.Params, &params); err != nil {
		t.Fatalf("root recovery params: %v", err)
	}
	if params.ThreadID != "reconnect-root" || params.Ref != rootRef {
		t.Fatalf("root recovery target = %+v, want reconnect-root/%s", params, rootRef)
	}
	<-acknowledged
	select {
	case extra := <-root.Notifications():
		t.Fatalf("reconnect emitted extra root notification %+v", extra)
	default:
	}
	select {
	case extra := <-child.Notifications():
		t.Fatalf("targeted reconnect resync reached child %+v", extra)
	default:
	}
	if got := lease.listenCallCount(); got != 1 {
		t.Fatalf("RelaySession Listen calls after reconnect resync = %d, want one resumed canonical listener", got)
	}
}

// The reconnect resync above is targeted at the canonical ref on purpose. The
// resync recovery publishes when the daemon has left the roster for good is
// the opposite case: nothing else will ever tell a subscriber on a read-only
// child alias that the daemon behind its session is gone, so it reaches every
// route the relay serves, each stamped with that route's own identity - the
// clients act on params.ref (issue #1318).
func TestHubRelayDaemonGoneResyncReachesEveryRouteWithItsOwnRef(t *testing.T) {
	const (
		rootRef  = "local:gone-root"
		childRef = "local:gone-child"
	)
	deliveries := make(chan appsource.RelayDelivery)
	lease := &scriptedRelaySessionLease{
		readFunc: func(params appwire.ThreadReadParams) (appsource.RelayReadResult, error) {
			ref, err := appwire.ParseRef(params.Ref)
			if err != nil {
				return appsource.RelayReadResult{}, err
			}
			return appsource.RelayReadResult{
				Response: appwire.ThreadReadResponse{Thread: appwire.Thread{
					ID: ref.ThreadID, Source: ref.SourceID,
					Evener: appwire.EvenerThread{Ref: params.Ref},
				}},
				Handoff: &guardedRelayHandoff{prepareAllowed: true, commitAllowed: true},
			}, nil
		},
		deliveries: deliveries,
	}
	source := &relaySessionTestSource{
		lease: lease,
		resolveRelay: func(appwire.ThreadReadParams) (appwire.Ref, error) {
			return appwire.ParseRef(rootRef)
		},
	}
	hub := newRelayTestServer(t, source)
	root := dialHubRPC(t, hub)
	defer root.Close()
	child := dialHubRPC(t, hub)
	defer child.Close()
	for _, client := range []*appwire.Client{root, child} {
		mustInitializeHubClient(t, client)
	}
	if _, err := root.ThreadRead(context.Background(), appwire.ThreadReadParams{Ref: rootRef, Subscribe: true}); err != nil {
		t.Fatalf("root ThreadRead: %v", err)
	}
	if _, err := child.ThreadRead(context.Background(), appwire.ThreadReadParams{Ref: childRef, Subscribe: true}); err != nil {
		t.Fatalf("child ThreadRead: %v", err)
	}

	acknowledged := make(chan struct{})
	deliveries <- appsource.RelayDelivery{
		Notification: appsource.DaemonGoneResync(),
		DaemonGone:   true,
		Acknowledge:  func() { close(acknowledged) },
	}
	<-acknowledged
	for _, subscriber := range []struct {
		name   string
		client *appwire.Client
		ref    string
	}{{"root", root, rootRef}, {"child", child, childRef}} {
		select {
		case got := <-subscriber.client.Notifications():
			if got.Method != appwire.NotifyEvenerThreadResync {
				t.Fatalf("%s received %q, want %q", subscriber.name, got.Method, appwire.NotifyEvenerThreadResync)
			}
			var params appwire.ThreadResyncParams
			if err := json.Unmarshal(got.Params, &params); err != nil {
				t.Fatalf("%s resync params: %v", subscriber.name, err)
			}
			want, _ := appwire.ParseRef(subscriber.ref)
			if params.Ref != subscriber.ref || params.ThreadID != want.ThreadID {
				t.Fatalf("%s resync names ref=%q threadId=%q, want its own %q/%q", subscriber.name, params.Ref, params.ThreadID, subscriber.ref, want.ThreadID)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s never received the daemon-gone resync", subscriber.name)
		}
	}
}

// TestHubRelayPublicationGuardTimeoutBroadcastsResync pins the lost-frame
// RoboRev finding: the per-frame publication guard waits for the target's
// ownership alias with a bounded timeout, and an explicit Resume can hold the
// alias longer than the guard. A publication that times out is skipped but
// still acknowledged, so without compensation the acknowledged frame is a
// silent gap in the subscriber's projection. On guard timeout the relay must
// broadcast a resync naming the target before the delivery is acknowledged.
func TestHubRelayPublicationGuardTimeoutBroadcastsResync(t *testing.T) {
	const (
		ref      = "local:guard-held"
		threadID = "guard-held"
	)
	deliveries := make(chan appsource.RelayDelivery)
	lease := &scriptedRelaySessionLease{
		readFunc: func(params appwire.ThreadReadParams) (appsource.RelayReadResult, error) {
			parsed, err := appwire.ParseRef(params.Ref)
			if err != nil {
				return appsource.RelayReadResult{}, err
			}
			return appsource.RelayReadResult{
				Response: appwire.ThreadReadResponse{Thread: appwire.Thread{
					ID: parsed.ThreadID, Source: parsed.SourceID,
					Evener: appwire.EvenerThread{Ref: params.Ref},
				}},
				Handoff: &guardedRelayHandoff{prepareAllowed: true, commitAllowed: true},
			}, nil
		},
		deliveries: deliveries,
	}
	source := &relaySessionTestSource{
		lease: lease,
		resolveRelay: func(appwire.ThreadReadParams) (appwire.Ref, error) {
			return appwire.ParseRef(ref)
		},
	}
	sources := appsource.NewRegistry()
	sources.Add(source)
	locks := hubcore.NewResumeLocks()
	appServer := newHubAppServer(testWebConfig(t, hubcore.WebConfig{
		ResumeLocks: locks,
	}), sources)
	hub := httptest.NewServer(http.HandlerFunc(appServer.ServeWebSocket))
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)
	if _, err := client.ThreadRead(context.Background(), appwire.ThreadReadParams{Ref: ref, Subscribe: true}); err != nil {
		t.Fatalf("ThreadRead: %v", err)
	}
	// An explicit Resume holds the session's ownership alias past the guard.
	locks.For(threadID).Lock()
	defer locks.For(threadID).Unlock()

	acknowledged := make(chan struct{})
	deliveries <- appsource.RelayDelivery{
		Notification: appwire.Notification{Method: "test/skipped-frame", Params: json.RawMessage(`{"threadId":"` + threadID + `"}`)},
		Acknowledge:  func() { close(acknowledged) },
	}
	<-acknowledged
	select {
	case got := <-client.Notifications():
		if got.Method != appwire.NotifyEvenerThreadResync {
			t.Fatalf("subscriber received %q, want the guard-timeout resync %q", got.Method, appwire.NotifyEvenerThreadResync)
		}
		var params appwire.ThreadResyncParams
		if err := json.Unmarshal(got.Params, &params); err != nil {
			t.Fatalf("resync params: %v", err)
		}
		if params.ThreadID != threadID || params.Ref != ref {
			t.Fatalf("resync names threadId=%q ref=%q, want %q/%q", params.ThreadID, params.Ref, threadID, ref)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("acknowledged publication skipped past the guard with no subscriber resync")
	}
}

// A daemon that died leaves its rendezvous file behind. The roster drops a
// file whose process is gone, and that is what lets the relay tell the
// subscriber the daemon is gone; the file alone must not keep a dead process
// dialable.
func TestHubRelayTellsSubscribersWhenTheDaemonProcessIsGone(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	daemon := startAliasRecoveryDaemon(t, "gone", "gone")
	hub := openSubscribedHub(ctx, t, daemon.entry, daemon.entry.SessionID, nil)

	// The daemon dies: its process is gone and its socket closes, but its
	// rendezvous file stays. The roster's watcher would refresh here; the
	// test does it.
	if err := daemon.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := daemon.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	hub.roster.Refresh()
	awaitRelayResync(t, hub.client.Notifications(), "gone", "local:gone", 10*time.Second)
}

// The roster keeps a confirmed daemon through a probe miss as long as its PID
// answers signal 0, so a daemon that crashed and had its PID reused would stay
// listed and its subscriber never told. Once the process behind the PID is
// verified not to be the daemon, the entry reads as crashed, leaves the
// listing, and the daemon is announced gone (see hubcore.ProcessIdentity).
func TestHubRelayAnnouncesGoneWhenARetainedDaemonsPIDIsReused(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	daemon := startAliasRecoveryDaemon(t, "reused", "reused")
	var identity atomic.Int32
	identity.Store(int32(hubcore.ProcessOwnsEntry))
	hub := openSubscribedHub(ctx, t, daemon.entry, daemon.entry.SessionID, func(rendezvous.Entry) hubcore.ProcessIdentity { return hubcore.ProcessIdentity(identity.Load()) })

	// The daemon crashes and its PID is reused: the endpoint stops answering,
	// the process (here, still the fixture's) is no longer the daemon.
	identity.Store(int32(hubcore.ProcessNotOwner))
	daemon.CloseEndpoint()
	hub.roster.Refresh()
	awaitRelayResync(t, hub.client.Notifications(), "reused", "local:reused", 10*time.Second)
}

// A daemon resync whose ref cannot be read is malformed. It fans out exactly
// as any malformed frame does (TestHubRelaySharedSessionAliasesDeliverEachNotificationOnce
// pins that), but the hub must not mistake it for its own daemon-gone
// announcement: that one is marked as the relay's own, not recognised by an
// absent target, so a frame like {"ref": null} reaches each route as the
// daemon sent it, never rewritten into a valid per-route re-read (review
// round 7 on #1325).
func TestHubRelayDoesNotPromoteAMalformedDaemonResync(t *testing.T) {
	const (
		rootRef  = "local:malformed-root"
		childRef = "local:malformed-child"
	)
	deliveries := make(chan appsource.RelayDelivery)
	lease := &scriptedRelaySessionLease{
		readFunc: func(params appwire.ThreadReadParams) (appsource.RelayReadResult, error) {
			ref, err := appwire.ParseRef(params.Ref)
			if err != nil {
				return appsource.RelayReadResult{}, err
			}
			return appsource.RelayReadResult{
				Response: appwire.ThreadReadResponse{Thread: appwire.Thread{
					ID: ref.ThreadID, Source: ref.SourceID,
					Evener: appwire.EvenerThread{Ref: params.Ref},
				}},
				Handoff: &guardedRelayHandoff{prepareAllowed: true, commitAllowed: true},
			}, nil
		},
		deliveries: deliveries,
	}
	source := &relaySessionTestSource{
		lease: lease,
		resolveRelay: func(appwire.ThreadReadParams) (appwire.Ref, error) {
			return appwire.ParseRef(rootRef)
		},
	}
	hub := newRelayTestServer(t, source)
	root := dialHubRPC(t, hub)
	defer root.Close()
	child := dialHubRPC(t, hub)
	defer child.Close()
	for _, client := range []*appwire.Client{root, child} {
		mustInitializeHubClient(t, client)
	}
	if _, err := root.ThreadRead(context.Background(), appwire.ThreadReadParams{Ref: rootRef, Subscribe: true}); err != nil {
		t.Fatalf("root ThreadRead: %v", err)
	}
	if _, err := child.ThreadRead(context.Background(), appwire.ThreadReadParams{Ref: childRef, Subscribe: true}); err != nil {
		t.Fatalf("child ThreadRead: %v", err)
	}

	const malformed = `{"ref":null}`
	acknowledged := make(chan struct{})
	deliveries <- appsource.RelayDelivery{
		Notification: appwire.Notification{Method: appwire.NotifyEvenerThreadResync, Params: json.RawMessage(malformed)},
		Acknowledge:  func() { close(acknowledged) },
	}
	<-acknowledged
	for _, subscriber := range []struct {
		name   string
		client *appwire.Client
	}{{"root", root}, {"child", child}} {
		select {
		case got := <-subscriber.client.Notifications():
			if got.Method != appwire.NotifyEvenerThreadResync || string(got.Params) != malformed {
				t.Fatalf("%s received the malformed daemon resync rewritten as %s %s, want it untouched", subscriber.name, got.Method, got.Params)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s never received the malformed daemon resync", subscriber.name)
		}
	}
}

// A daemon whose rendezvous claim changes identity mid-transition while a
// probe is missed is parked unresolved, off the listing; it is not announced
// gone until its claim is gone altogether.
func TestHubRelayKeepsDiallingAnUnconfirmedClaimAndAnnouncesGoneOnlyWhenItIsGone(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	daemon := startAliasRecoveryDaemon(t, "before", "before")
	hub := openSubscribedHub(ctx, t, daemon.entry, daemon.entry.SessionID, func(rendezvous.Entry) hubcore.ProcessIdentity { return hubcore.ProcessIdentityUnknown })

	// Mid-transition: the claim changes identity under the same PID while the
	// endpoint stops answering. The roster parks both claims unresolved.
	claim := daemon.entry
	claim.SessionID, claim.ThreadID = "after", "after"
	writeRendezvous(t, hub.runDir, claim)
	daemon.server.Close()
	hub.roster.Refresh()
	if len(hub.roster.List()) != 0 || len(hub.roster.UnconfirmedEntries()) == 0 {
		t.Fatalf("expected the claims parked unresolved, got listed=%+v unconfirmed=%+v", hub.roster.List(), hub.roster.UnconfirmedEntries())
	}
	select {
	case got := <-hub.client.Notifications():
		if got.Method == appwire.NotifyEvenerThreadResync {
			t.Fatalf("an unresolved claim was announced gone: %s", got.Params)
		}
	case <-time.After(1500 * time.Millisecond):
	}

	// The claim is gone altogether: now the daemon is gone.
	if err := os.Remove(filepath.Join(hub.runDir, strconv.Itoa(claim.PID)+".json")); err != nil {
		t.Fatal(err)
	}
	hub.roster.Refresh()
	awaitRelayResync(t, hub.client.Notifications(), "before", "local:before", 10*time.Second)
}

// subscribedHub is a hub over one rendezvous entry with a client subscribed to
// that entry's session: the shape every "the daemon left" test starts from.
type subscribedHub struct {
	runDir string
	roster *hubcore.Roster
	wire   *httptest.Server
	client *appwire.Client
}

// openSubscribedHub writes entry into a fresh rendezvous directory, builds a
// hub over a roster of it (with identity, if given, standing in for the
// host's process inspection), and subscribes a client to sessionID.
func openSubscribedHub(ctx context.Context, t *testing.T, entry rendezvous.Entry, sessionID string, identity func(rendezvous.Entry) hubcore.ProcessIdentity) subscribedHub {
	t.Helper()
	return openSubscribedHubWithSetup(ctx, t, entry, sessionID, identity, nil)
}

// openSubscribedHubWithSetup is openSubscribedHub with a hook that runs on the
// hub's AppWire server before it serves a connection.
func openSubscribedHubWithSetup(ctx context.Context, t *testing.T, entry rendezvous.Entry, sessionID string, identity func(rendezvous.Entry) hubcore.ProcessIdentity, setup func(*appserver.Server)) subscribedHub {
	t.Helper()
	runDir := t.TempDir()
	writeRendezvous(t, runDir, entry)
	roster := hubcore.NewRoster(runDir, &hubcore.StatusProber{})
	if identity != nil {
		roster.SetProcessIdentity(identity)
	}
	roster.Refresh()
	if _, ok := roster.Find(sessionID); !ok {
		t.Fatalf("the daemon %q was not confirmed into the roster", sessionID)
	}
	sources := newHubSourceRegistry(hubcore.WebConfig{Roster: roster})
	server := newHubAppServer(testWebConfig(t, hubcore.WebConfig{Roster: roster}), sources)
	if setup != nil {
		setup(server)
	}
	wire := httptest.NewServer(http.HandlerFunc(server.ServeWebSocket))
	t.Cleanup(wire.Close)
	client := dialHubRPC(t, wire)
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.Initialize(ctx, appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: "local:" + sessionID, Subscribe: true}); err != nil {
		t.Fatal(err)
	}
	return subscribedHub{runDir: runDir, roster: roster, wire: wire, client: client}
}

// The daemon-gone announcement is addressed to every subscriber of the
// daemon, including one whose subscription is mid-flight: a route being bound
// while the announcement fans out must still hear it once bound.
func TestHubRelayDaemonGoneReachesARouteBoundDuringTheFanOut(t *testing.T) {
	const (
		rootRef  = "local:midflight-root"
		childRef = "local:midflight-child"
	)
	deliveries := make(chan appsource.RelayDelivery)
	childReadEntered, releaseChildRead := make(chan struct{}), make(chan struct{})
	lease := &scriptedRelaySessionLease{
		readFunc: func(params appwire.ThreadReadParams) (appsource.RelayReadResult, error) {
			if params.Ref == childRef {
				close(childReadEntered)
				<-releaseChildRead
			}
			ref, err := appwire.ParseRef(params.Ref)
			if err != nil {
				return appsource.RelayReadResult{}, err
			}
			return appsource.RelayReadResult{
				Response: appwire.ThreadReadResponse{Thread: appwire.Thread{
					ID: ref.ThreadID, Source: ref.SourceID,
					Evener: appwire.EvenerThread{Ref: params.Ref},
				}},
				Handoff: &guardedRelayHandoff{prepareAllowed: true, commitAllowed: true},
			}, nil
		},
		deliveries: deliveries,
	}
	source := &relaySessionTestSource{
		lease: lease,
		resolveRelay: func(appwire.ThreadReadParams) (appwire.Ref, error) {
			return appwire.ParseRef(rootRef)
		},
	}
	hub := newRelayTestServer(t, source)
	root := dialHubRPC(t, hub)
	defer root.Close()
	child := dialHubRPC(t, hub)
	defer child.Close()
	for _, client := range []*appwire.Client{root, child} {
		mustInitializeHubClient(t, client)
	}
	if _, err := root.ThreadRead(context.Background(), appwire.ThreadReadParams{Ref: rootRef, Subscribe: true}); err != nil {
		t.Fatalf("root ThreadRead: %v", err)
	}
	childRead := make(chan error, 1)
	go func() {
		_, err := child.ThreadRead(context.Background(), appwire.ThreadReadParams{Ref: childRef, Subscribe: true})
		childRead <- err
	}()
	<-childReadEntered

	// The daemon is announced gone while the child's route is being bound.
	acknowledged := make(chan struct{})
	deliveries <- appsource.RelayDelivery{
		Notification: appsource.DaemonGoneResync(),
		DaemonGone:   true,
		Acknowledge:  func() { close(acknowledged) },
		Proceed:      func() {},
	}
	expectRelayResync(t, root.Notifications(), "midflight-root", rootRef)
	// The relay session's acknowledgement does not wait for the route being
	// bound: that route's read is what the acknowledgement would gate.
	select {
	case <-acknowledged:
	case <-time.After(5 * time.Second):
		t.Fatal("the announcement was not acknowledged once every subscribed route had heard it")
	}

	close(releaseChildRead)
	if err := <-childRead; err != nil {
		t.Fatalf("child ThreadRead: %v", err)
	}
	awaitRelayResync(t, child.Notifications(), "midflight-child", childRef, 5*time.Second)
}

// A departure is retained while a read is in flight, and its retention is
// decided after the pass that serves the routes already bound. A read that
// binds and releases its route during that pass is missing from the pass's
// target snapshot, and the retention decision then sees no command owner
// left. The departure must still reach the route that joined mid-pass.
func TestHubRelayDaemonGoneReachesARouteBoundWhileAnotherRouteIsServed(t *testing.T) {
	const (
		rootThreadID  = "midflight-served-root"
		childThreadID = "midflight-served-child"
	)
	rootRef := "local:" + rootThreadID
	childRef := "local:" + childThreadID
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	deliveries := make(chan appsource.RelayDelivery)
	childReadEntered, releaseChildRead := make(chan struct{}), make(chan struct{})
	lease := &scriptedRelaySessionLease{
		readFunc: func(params appwire.ThreadReadParams) (appsource.RelayReadResult, error) {
			if params.Ref == childRef {
				close(childReadEntered)
				<-releaseChildRead
			}
			ref, err := appwire.ParseRef(params.Ref)
			if err != nil {
				return appsource.RelayReadResult{}, err
			}
			return appsource.RelayReadResult{
				Response: appwire.ThreadReadResponse{Thread: appwire.Thread{
					ID: ref.ThreadID, Source: ref.SourceID,
					Evener: appwire.EvenerThread{Ref: params.Ref},
				}},
				Handoff: &guardedRelayHandoff{prepareAllowed: true, commitAllowed: true},
			}, nil
		},
		deliveries: deliveries,
	}
	source := &relaySessionTestSource{
		lease: lease,
		resolveRelay: func(appwire.ThreadReadParams) (appwire.Ref, error) {
			return appwire.ParseRef(rootRef)
		},
	}

	// Park the fan-out inside the root's departure publication. The pass took
	// its target snapshot before the child's read, still blocked ahead of its
	// own publish, could bind its route.
	publicationEntered, releasePublication := make(chan struct{}), make(chan struct{})
	var armed atomic.Bool
	cfg := testWebConfig(t, hubcore.WebConfig{})
	cfg.RelayHooks.AfterCanonicalPublishEntry = func(relayKey string, notification appwire.Notification) {
		if relayKey == rootRef && notification.Method == appwire.NotifyEvenerThreadResync && armed.CompareAndSwap(true, false) {
			close(publicationEntered)
			<-releasePublication
		}
	}

	var relays *hubRelay
	previousObserveRelay := observeHubRelay
	observeHubRelay = func(r *hubRelay) { relays = r }
	sources := appsource.NewRegistry()
	sources.Add(source)
	appServer := newHubAppServer(cfg, sources)
	observeHubRelay = previousObserveRelay
	hub := httptest.NewServer(http.HandlerFunc(appServer.ServeWebSocket))
	defer hub.Close()
	root := dialHubRPC(t, hub)
	defer root.Close()
	child := dialHubRPC(t, hub)
	defer child.Close()
	for _, client := range []*appwire.Client{root, child} {
		mustInitializeHubClient(t, client)
	}
	if _, err := root.ThreadRead(ctx, appwire.ThreadReadParams{Ref: rootRef, Subscribe: true}); err != nil {
		t.Fatalf("root ThreadRead: %v", err)
	}
	if relays == nil {
		t.Fatal("hub relay was not observed")
	}
	// The response reaches the client before the relay commits the
	// subscription and releases its command owner; the pass this test parks
	// runs only once the root is a live, released route.
	awaitActivityRelayCondition(ctx, t, func() bool {
		return relays.relayCommandCount(rootRef) == 0 && appServer.SubscriberCount(rootRef) == 1
	}, "root route did not become live")

	armed.Store(true)
	childRead := make(chan error, 1)
	go func() {
		_, err := child.ThreadRead(ctx, appwire.ThreadReadParams{Ref: childRef, Subscribe: true})
		childRead <- err
	}()
	awaitActivityRelaySignal(ctx, t, childReadEntered, "child read did not enter")

	acknowledged := make(chan struct{})
	deliveries <- appsource.RelayDelivery{
		Notification: appsource.DaemonGoneResync(),
		DaemonGone:   true,
		Acknowledge:  func() { close(acknowledged) },
		Proceed:      func() {},
	}
	awaitActivityRelaySignal(ctx, t, publicationEntered, "the departure was not published to the root route")

	// Bind and release the child route while the fan-out is still serving the
	// root, so both happen after this pass took its target snapshot.
	close(releaseChildRead)
	if err := <-childRead; err != nil {
		t.Fatalf("child ThreadRead: %v", err)
	}
	awaitActivityRelayCondition(ctx, t, func() bool {
		return relays.relayCommandCount(childRef) == 0 && appServer.SubscriberCount(childRef) == 1
	}, "child route did not become live and released")
	close(releasePublication)

	awaitActivityRelaySignal(ctx, t, acknowledged, "the announcement was not acknowledged")
	awaitRelayResync(t, child.Notifications(), childThreadID, childRef, 5*time.Second)
	awaitRelayResync(t, root.Notifications(), rootThreadID, rootRef, 5*time.Second)
}

// A departure retained for a route that is still binding must be served even
// when the loop selects an ordinary notification before it can wake on the
// route change that retention left pending. Refreshing the parked wake at
// that point would replace the closed channel and lose the departure.
func TestHubRelayDaemonGoneSurvivesAnOrdinaryDeliverySelectedFirst(t *testing.T) {
	const (
		rootThreadID  = "ordinary-selected-root"
		childThreadID = "ordinary-selected-child"
	)
	rootRef := "local:" + rootThreadID
	childRef := "local:" + childThreadID
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()

	deliveries := make(chan appsource.RelayDelivery)
	childReadEntered, releaseChildRead := make(chan struct{}), make(chan struct{})
	lease := &scriptedRelaySessionLease{
		readFunc: func(params appwire.ThreadReadParams) (appsource.RelayReadResult, error) {
			if params.Ref == childRef {
				close(childReadEntered)
				<-releaseChildRead
			}
			ref, err := appwire.ParseRef(params.Ref)
			if err != nil {
				return appsource.RelayReadResult{}, err
			}
			return appsource.RelayReadResult{
				Response: appwire.ThreadReadResponse{Thread: appwire.Thread{
					ID: ref.ThreadID, Source: ref.SourceID,
					Evener: appwire.EvenerThread{Ref: params.Ref},
				}},
				Handoff: &guardedRelayHandoff{prepareAllowed: true, commitAllowed: true},
			}, nil
		},
		deliveries: deliveries,
	}
	source := &relaySessionTestSource{
		lease: lease,
		resolveRelay: func(appwire.ThreadReadParams) (appwire.Ref, error) {
			return appwire.ParseRef(rootRef)
		},
	}

	// Park the second accepted delivery, the ordinary one, before the loop
	// refreshes the wake the retained departure is parked on.
	acceptEntered, releaseAccept := make(chan struct{}), make(chan struct{})
	var accepted atomic.Int32
	acceptObservation := func() {
		if accepted.Add(1) == 2 {
			close(acceptEntered)
			<-releaseAccept
		}
	}
	t.Cleanup(installAtomicObserver(&observeHubRelayAcceptEntry, acceptObservation))

	var relays *hubRelay
	previousObserveRelay := observeHubRelay
	observeHubRelay = func(r *hubRelay) { relays = r }
	sources := appsource.NewRegistry()
	sources.Add(source)
	appServer := newHubAppServer(testWebConfig(t, hubcore.WebConfig{}), sources)
	observeHubRelay = previousObserveRelay
	hub := httptest.NewServer(http.HandlerFunc(appServer.ServeWebSocket))
	defer hub.Close()
	root := dialHubRPC(t, hub)
	defer root.Close()
	child := dialHubRPC(t, hub)
	defer child.Close()
	for _, client := range []*appwire.Client{root, child} {
		mustInitializeHubClient(t, client)
	}
	if _, err := root.ThreadRead(ctx, appwire.ThreadReadParams{Ref: rootRef, Subscribe: true}); err != nil {
		t.Fatalf("root ThreadRead: %v", err)
	}
	if relays == nil {
		t.Fatal("hub relay was not observed")
	}
	awaitActivityRelayCondition(ctx, t, func() bool {
		return relays.relayCommandCount(rootRef) == 0 && appServer.SubscriberCount(rootRef) == 1
	}, "root route did not become live")

	childRead := make(chan error, 1)
	go func() {
		_, err := child.ThreadRead(ctx, appwire.ThreadReadParams{Ref: childRef, Subscribe: true})
		childRead <- err
	}()
	awaitActivityRelaySignal(ctx, t, childReadEntered, "child read did not enter")

	// The departure reaches the live root route and is retained for the
	// child's read in flight.
	acknowledged := make(chan struct{})
	var acknowledgedOnce sync.Once
	deliveries <- appsource.RelayDelivery{
		Notification: appsource.DaemonGoneResync(),
		DaemonGone:   true,
		Acknowledge:  func() { acknowledgedOnce.Do(func() { close(acknowledged) }) },
		Proceed:      func() {},
	}
	awaitRelayResync(t, root.Notifications(), rootThreadID, rootRef, 5*time.Second)
	awaitActivityRelaySignal(ctx, t, acknowledged, "the retained departure was not acknowledged")

	// The only ready select case is this ordinary delivery: the wake the
	// departure is parked on stays open until the child binds.
	ordinaryAcknowledged := make(chan struct{})
	ordinaryParams := testRawJSON(t, appwire.OverlayDeltaParams{
		Ref: rootRef, ThreadID: rootThreadID, Delta: "ordinary",
	})
	go func() {
		deliveries <- appsource.RelayDelivery{
			Notification: appwire.Notification{
				Method: appwire.NotifyOverlayDelta,
				Params: ordinaryParams,
			},
			Acknowledge: func() { close(ordinaryAcknowledged) },
		}
	}()
	awaitActivityRelaySignal(ctx, t, acceptEntered, "the ordinary delivery was not accepted")

	// Bind and release the child route while the ordinary delivery is
	// parked, so the wake the departure is parked on closes before the loop
	// could refresh it.
	close(releaseChildRead)
	if err := <-childRead; err != nil {
		t.Fatalf("child ThreadRead: %v", err)
	}
	awaitActivityRelayCondition(ctx, t, func() bool {
		return relays.relayCommandCount(childRef) == 0 && appServer.SubscriberCount(childRef) == 1
	}, "child route did not become live and released")
	close(releaseAccept)

	awaitRelayResync(t, child.Notifications(), childThreadID, childRef, 5*time.Second)
	if got := <-root.Notifications(); got.Method != appwire.NotifyOverlayDelta {
		t.Fatalf("root notification method = %q, want %q", got.Method, appwire.NotifyOverlayDelta)
	}
	awaitActivityRelaySignal(ctx, t, ordinaryAcknowledged, "the ordinary delivery was not acknowledged")
}

// A hub built without a roster has no local daemons to list, and says so: it
// registers no local source, so a local ref is refused as "source not found"
// rather than resolved against a source that quietly lists nothing.
func TestHubSourceRegistryWithoutRosterHasNoLocalSource(t *testing.T) {
	sources := newHubSourceRegistry(hubcore.WebConfig{RunDir: t.TempDir()})
	if _, ok := sources.Source("local"); ok {
		t.Fatal("a roster-less hub registered a local source")
	}
	if _, err := sourceForThread(sources, "local:anything", ""); err == nil {
		t.Fatal("a local ref resolved on a hub with no roster")
	}
}

// Between the relay publishing a route and the appserver installing the
// client's subscription on it, a broadcast on that key reaches nobody. A
// departure announced in that window must still reach the subscriber once
// the subscription lands.
func TestHubRelayDaemonGoneAnnouncedBetweenPublishAndSubscribeStillArrives(t *testing.T) {
	const (
		rootRef  = "local:gap-root"
		childRef = "local:gap-child"
	)
	deliveries := make(chan appsource.RelayDelivery)
	lease := &scriptedRelaySessionLease{
		readFunc: func(params appwire.ThreadReadParams) (appsource.RelayReadResult, error) {
			ref, err := appwire.ParseRef(params.Ref)
			if err != nil {
				return appsource.RelayReadResult{}, err
			}
			return appsource.RelayReadResult{
				Response: appwire.ThreadReadResponse{Thread: appwire.Thread{
					ID: ref.ThreadID, Source: ref.SourceID,
					Evener: appwire.EvenerThread{Ref: params.Ref},
				}},
				Handoff: &guardedRelayHandoff{prepareAllowed: true, commitAllowed: true},
			}, nil
		},
		deliveries: deliveries,
	}
	source := &relaySessionTestSource{
		lease: lease,
		resolveRelay: func(appwire.ThreadReadParams) (appwire.Ref, error) {
			return appwire.ParseRef(rootRef)
		},
	}
	sources := appsource.NewRegistry()
	sources.Add(source)
	appServer := newHubAppServer(testWebConfig(t, hubcore.WebConfig{}), sources)
	// The gate fires right before each subscription registers; armed for the
	// child's read only, it holds that read in the publish-to-subscribe
	// window while the departure is announced.
	var gateArmed atomic.Bool
	gateEntered, gateRelease := make(chan struct{}, 1), make(chan struct{})
	appServer.SetBeforeSubscriptionGate(func() {
		if gateArmed.CompareAndSwap(true, false) {
			gateEntered <- struct{}{}
			<-gateRelease
		}
	})
	hub := httptest.NewServer(http.HandlerFunc(appServer.ServeWebSocket))
	defer hub.Close()
	root := dialHubRPC(t, hub)
	defer root.Close()
	child := dialHubRPC(t, hub)
	defer child.Close()
	for _, client := range []*appwire.Client{root, child} {
		mustInitializeHubClient(t, client)
	}
	if _, err := root.ThreadRead(context.Background(), appwire.ThreadReadParams{Ref: rootRef, Subscribe: true}); err != nil {
		t.Fatalf("root ThreadRead: %v", err)
	}
	gateArmed.Store(true)
	childRead := make(chan error, 1)
	go func() {
		_, err := child.ThreadRead(context.Background(), appwire.ThreadReadParams{Ref: childRef, Subscribe: true})
		childRead <- err
	}()
	<-gateEntered

	acknowledged := make(chan struct{})
	deliveries <- appsource.RelayDelivery{
		Notification: appsource.DaemonGoneResync(),
		DaemonGone:   true,
		Acknowledge:  func() { close(acknowledged) },
		Proceed:      func() {},
	}
	expectRelayResync(t, root.Notifications(), "gap-root", rootRef)
	select {
	case <-acknowledged:
	case <-time.After(5 * time.Second):
		t.Fatal("the announcement was not acknowledged once every subscribed route had heard it")
	}
	close(gateRelease)
	if err := <-childRead; err != nil {
		t.Fatalf("child ThreadRead: %v", err)
	}
	awaitRelayResync(t, child.Notifications(), "gap-child", childRef, 5*time.Second)
}

// A departure announced while a second client is joining the same route must
// reach that client once its subscription lands. Counting a route served on
// its subscriber count alone hands the announcement to the incumbent and
// loses it for the subscriber still binding.
func TestHubRelayDaemonGoneReachesJoiningSubscriberOnTheSameRoute(t *testing.T) {
	const sessionID = "same-route"
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	rootRef := appwire.Ref{SourceID: appwire.LocalSourceID, ThreadID: sessionID}.String()

	// The retained delivery proves the real daemon's departure reached the
	// fan-out while the joining read still held its command owner, which is
	// the ordering this test needs before it releases that read.
	departureRetained := make(chan struct{})
	var retainedOnce sync.Once
	pendingObservation := func(n int) {
		if n >= 1 {
			retainedOnce.Do(func() { close(departureRetained) })
		}
	}
	t.Cleanup(installAtomicObserver(&observeHubRelayPending, pendingObservation))

	daemon := startAliasRecoveryDaemon(t, sessionID, sessionID)
	var gateArmed *atomic.Bool
	var gateEntered <-chan struct{}
	var gateRelease func()
	hub := openSubscribedHubWithSetup(ctx, t, daemon.entry, sessionID, nil, func(server *appserver.Server) {
		gateArmed, gateEntered, gateRelease = installRelayProgressGate(ctx, server)
	})
	joining := dialHubRPC(t, hub.wire)
	t.Cleanup(func() { _ = joining.Close() })
	if _, err := joining.Initialize(ctx, appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	gateArmed.Store(true)
	joiningRead := make(chan error, 1)
	go func() {
		_, err := joining.ThreadRead(ctx, appwire.ThreadReadParams{Ref: rootRef, Subscribe: true})
		joiningRead <- err
	}()
	awaitActivityRelaySignal(ctx, t, gateEntered, "joining read did not reach the subscription gate")

	if err := daemon.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := daemon.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	hub.roster.Refresh()
	select {
	case <-departureRetained:
	case <-ctx.Done():
		t.Fatal("the daemon-gone delivery never reached the relay fan-out")
	}
	gateRelease()
	if err := <-joiningRead; err != nil {
		t.Fatalf("joining ThreadRead: %v", err)
	}
	// The joining subscriber hears the departure after its own response, and
	// the subscriber that was already on the route still hears it.
	awaitRelayResync(t, joining.Notifications(), sessionID, rootRef, 10*time.Second)
	awaitRelayResync(t, hub.client.Notifications(), sessionID, rootRef, 10*time.Second)
}

// parkDaemonGoneRetention parks the fan-out at its first retention decision
// until release is called, after reporting that the decision was reached.
func parkDaemonGoneRetention(ctx context.Context, t *testing.T) (<-chan struct{}, func()) {
	t.Helper()
	reached := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	t.Cleanup(installAtomicObserver(&observeHubRelayDaemonGoneRetention, func() {
		once.Do(func() {
			close(reached)
			select {
			case <-release:
			case <-ctx.Done():
			}
		})
	}))
	return reached, sync.OnceFunc(func() { close(release) })
}

// The fan-out decides retention after its per-route target pass. A joining
// read that releases between the route's command check and that retention
// decision must not let the delivery be dropped for the whole route: the
// deferral itself has to keep the delivery pending.
func TestHubRelayDaemonGoneRetainsDeferredRouteAfterJoiningReadReleases(t *testing.T) {
	const sessionID = "release-before-retention"
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	rootRef := appwire.Ref{SourceID: appwire.LocalSourceID, ThreadID: sessionID}.String()

	var relays *hubRelay
	previousObserveRelay := observeHubRelay
	observeHubRelay = func(r *hubRelay) { relays = r }
	t.Cleanup(func() { observeHubRelay = previousObserveRelay })

	// Park the fan-out after it deferred the joining route and before it
	// reads retention, then release the read's command owner while parked.
	retentionReached, releaseRetention := parkDaemonGoneRetention(ctx, t)

	daemon := startAliasRecoveryDaemon(t, sessionID, sessionID)
	var gateArmed *atomic.Bool
	var gateEntered <-chan struct{}
	var gateRelease func()
	hub := openSubscribedHubWithSetup(ctx, t, daemon.entry, sessionID, nil, func(server *appserver.Server) {
		gateArmed, gateEntered, gateRelease = installRelayProgressGate(ctx, server)
	})
	if relays == nil {
		t.Fatal("hub relay was not observed")
	}
	joining := dialHubRPC(t, hub.wire)
	t.Cleanup(func() { _ = joining.Close() })
	if _, err := joining.Initialize(ctx, appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	gateArmed.Store(true)
	joiningRead := make(chan error, 1)
	go func() {
		_, err := joining.ThreadRead(ctx, appwire.ThreadReadParams{Ref: rootRef, Subscribe: true})
		joiningRead <- err
	}()
	awaitActivityRelaySignal(ctx, t, gateEntered, "joining read did not reach the subscription gate")

	if err := daemon.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := daemon.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	hub.roster.Refresh()
	awaitActivityRelaySignal(ctx, t, retentionReached, "fan-out did not defer the joining route")
	gateRelease()
	if err := <-joiningRead; err != nil {
		t.Fatalf("joining ThreadRead: %v", err)
	}
	awaitActivityRelayCondition(ctx, t, func() bool {
		return relays.relayCommandCount(rootRef) == 0
	}, "joining read did not release its command owner")
	releaseRetention()
	// Both the incumbent and the released joining subscriber still hear the
	// departure once the deferred route is served.
	awaitRelayResync(t, hub.client.Notifications(), sessionID, rootRef, 10*time.Second)
	awaitRelayResync(t, joining.Notifications(), sessionID, rootRef, 10*time.Second)
}

// A route whose first subscriber is still binding has no incumbent to hear a
// departure early. The pass sees no subscriber and the read's command owner,
// and the read releases before retention is decided, so routesPending() alone
// is already false at that decision: only the route's own deferral keeps the
// delivery pending for the joiner. A second route with no subscriber and no
// read in flight is closed: skipping it must not defer, or the delivery stayed
// pending to hand a later first subscriber a stale resync.
func TestHubRelayDaemonGoneRetainsRouteAwaitingItsFirstSubscriber(t *testing.T) {
	const (
		rootRef   = "local:first-subscriber-root"
		childRef  = "local:first-subscriber-child"
		closedRef = "local:first-subscriber-closed"
	)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	previousIdleInterval := hubRelayIdleInterval
	hubRelayIdleInterval = time.Hour
	t.Cleanup(func() { hubRelayIdleInterval = previousIdleInterval })

	var relays *hubRelay
	previousObserveRelay := observeHubRelay
	observeHubRelay = func(r *hubRelay) { relays = r }
	t.Cleanup(func() { observeHubRelay = previousObserveRelay })

	var retained atomic.Int64
	t.Cleanup(installAtomicObserver(&observeHubRelayPending, func(n int) {
		retained.Store(int64(n))
	}))

	// Park the fan-out after it deferred the child route and before it reads
	// retention, then release the child's read while parked.
	retentionReached, releaseRetention := parkDaemonGoneRetention(ctx, t)

	deliveries := make(chan appsource.RelayDelivery)
	lease := &scriptedRelaySessionLease{
		readFunc: func(params appwire.ThreadReadParams) (appsource.RelayReadResult, error) {
			ref, err := appwire.ParseRef(params.Ref)
			if err != nil {
				return appsource.RelayReadResult{}, err
			}
			return appsource.RelayReadResult{
				Response: appwire.ThreadReadResponse{Thread: appwire.Thread{
					ID: ref.ThreadID, Source: ref.SourceID,
					Evener: appwire.EvenerThread{Ref: params.Ref},
				}},
				Handoff: &guardedRelayHandoff{prepareAllowed: true, commitAllowed: true},
			}, nil
		},
		deliveries: deliveries,
	}
	source := &relaySessionTestSource{
		lease: lease,
		resolveRelay: func(appwire.ThreadReadParams) (appwire.Ref, error) {
			return appwire.ParseRef(rootRef)
		},
	}
	sources := appsource.NewRegistry()
	sources.Add(source)
	appServer := newHubAppServer(testWebConfig(t, hubcore.WebConfig{}), sources)
	gateArmed, gateEntered, gateRelease := installRelayProgressGate(ctx, appServer)
	hub := httptest.NewServer(http.HandlerFunc(appServer.ServeWebSocket))
	defer hub.Close()
	root := dialHubRPC(t, hub)
	defer root.Close()
	child := dialHubRPC(t, hub)
	defer child.Close()
	for _, client := range []*appwire.Client{root, child} {
		if _, err := client.Initialize(ctx, appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
	}
	if _, err := root.ThreadRead(ctx, appwire.ThreadReadParams{Ref: rootRef, Subscribe: true}); err != nil {
		t.Fatalf("root ThreadRead: %v", err)
	}
	if relays == nil {
		t.Fatal("hub relay was not observed")
	}
	// Bind a child route, then drop its only subscriber. The route survives
	// with no subscriber and no read in flight, the closed shape this test
	// needs beside the route whose first subscriber is still binding.
	if _, err := child.ThreadRead(ctx, appwire.ThreadReadParams{Ref: closedRef, Subscribe: true}); err != nil {
		t.Fatalf("closed route ThreadRead: %v", err)
	}
	if _, err := child.ThreadUnsubscribe(ctx, appwire.ThreadUnsubscribeParams{Ref: closedRef}); err != nil {
		t.Fatalf("closed route ThreadUnsubscribe: %v", err)
	}
	awaitActivityRelayCondition(ctx, t, func() bool {
		return appServer.SubscriberCount(closedRef) == 0 && relays.relayCommandCount(closedRef) == 0
	}, "closed route did not drain its subscriber and command owner")
	gateArmed.Store(true)
	childRead := make(chan error, 1)
	go func() {
		_, err := child.ThreadRead(ctx, appwire.ThreadReadParams{Ref: childRef, Subscribe: true})
		childRead <- err
	}()
	awaitActivityRelaySignal(ctx, t, gateEntered, "child read did not reach the subscription gate")

	// The child route has no incumbent: this pass must defer on the read's
	// command owner alone, with no subscriber count to justify it.
	deliveries <- appsource.RelayDelivery{
		Notification: appsource.DaemonGoneResync(),
		DaemonGone:   true,
	}
	awaitActivityRelaySignal(ctx, t, retentionReached, "fan-out did not reach the retention decision")

	gateRelease()
	if err := <-childRead; err != nil {
		t.Fatalf("child ThreadRead: %v", err)
	}
	awaitActivityRelayCondition(ctx, t, func() bool {
		return relays.relayCommandCount(childRef) == 0
	}, "child read did not release its command owner")
	releaseRetention()
	awaitRelayResync(t, child.Notifications(), "first-subscriber-child", childRef, 10*time.Second)
	// The closed route kept nobody waiting for the departure, so the delivery
	// is complete and released rather than parked until an unrelated route
	// change.
	settleCtx, settleCancel := context.WithTimeout(ctx, 5*time.Second)
	defer settleCancel()
	awaitActivityRelayCondition(settleCtx, t, func() bool {
		return retained.Load() == 0
	}, "daemon-gone delivery stayed pending for a route with no read in flight")
}

// A legacy rendezvous entry names no session; the probe resolves one and the
// relay session is keyed by it. The departure announcement carries that
// resolved id, or it never finds the relay session to tell.
func TestHubRelayAnnouncesGoneForALegacyEntryThroughItsResolvedSession(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	daemon := startAliasRecoveryDaemon(t, "resolved", "resolved")
	legacy := daemon.entry
	legacy.SessionID, legacy.ThreadID, legacy.WorkspaceRef = "", "legacy-thread", ""
	hub := openSubscribedHub(ctx, t, legacy, "resolved", nil)

	if err := daemon.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := daemon.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	hub.roster.Refresh()
	awaitRelayResync(t, hub.client.Notifications(), "resolved", "local:resolved", 10*time.Second)
}

func TestHubAtomicRejoinFansOutAndAcknowledgesAfterResponse(t *testing.T) {
	thread := appwire.Thread{
		ID:        "thread-delivery",
		SessionID: "thread-delivery",
		Source:    "local",
		Evener:    appwire.EvenerThread{Ref: "local:thread-delivery"},
	}
	deliveries := make(chan appsource.RelayDelivery, 1)
	acknowledged := make(chan struct{})
	handoff := &recordingRelayHandoff{
		committed: make(chan struct{}),
		aborted:   make(chan struct{}),
		onCommit: func() {
			deliveries <- appsource.RelayDelivery{
				Notification: appwire.Notification{
					Method: appwire.NotifyOverlayDelta,
					Params: testRawJSON(t, appwire.OverlayDeltaParams{
						ThreadID: thread.ID,
						Ref:      thread.Evener.Ref,
						Delta:    "after snapshot",
					}),
				},
				Acknowledge: func() { close(acknowledged) },
			}
		},
	}
	lease := &scriptedRelaySessionLease{
		readResult: appsource.RelayReadResult{
			Response: appwire.ThreadReadResponse{Thread: thread},
			Handoff:  handoff,
		},
		deliveries: deliveries,
	}
	source := &relaySessionTestSource{
		thread: thread,
		lease:  lease,
	}
	sources := appsource.NewRegistry()
	sources.Add(source)
	appServer := newHubAppServer(testWebConfig(t, hubcore.WebConfig{}), sources)
	hub := httptest.NewServer(http.HandlerFunc(appServer.ServeWebSocket))
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)

	if _, err := client.ThreadRead(context.Background(), appwire.ThreadReadParams{
		Ref:       thread.Evener.Ref,
		Subscribe: true,
	}); err != nil {
		t.Fatalf("ThreadRead: %v", err)
	}
	if got := appServer.SubscriberCount("local:" + thread.ID); got != 1 {
		t.Fatalf("qualified relay subscriber count = %d, want 1", got)
	}
	notification := <-client.Notifications()
	if notification.Method != appwire.NotifyOverlayDelta {
		t.Fatalf("notification method = %q, want %q", notification.Method, appwire.NotifyOverlayDelta)
	}
	<-acknowledged
}

func TestHubAtomicRejoinWritesResponseBeforePostCutNotification(t *testing.T) {
	thread := appwire.Thread{
		ID:        "thread-wire-order",
		SessionID: "thread-wire-order",
		Source:    "local",
		Evener:    appwire.EvenerThread{Ref: "local:thread-wire-order"},
	}
	deliveries := make(chan appsource.RelayDelivery, 1)
	handoff := &recordingRelayHandoff{
		committed: make(chan struct{}),
		aborted:   make(chan struct{}),
		onCommit: func() {
			deliveries <- appsource.RelayDelivery{
				Notification: appwire.Notification{
					Method: appwire.NotifyOverlayDelta,
					Params: testRawJSON(t, appwire.OverlayDeltaParams{
						ThreadID: thread.ID,
						Ref:      thread.Evener.Ref,
						Delta:    "after snapshot",
					}),
				},
				Acknowledge: func() {},
			}
		},
	}
	source := &relaySessionTestSource{
		thread: thread,
		lease: &scriptedRelaySessionLease{
			readResult: appsource.RelayReadResult{
				Response: appwire.ThreadReadResponse{Thread: thread},
				Handoff:  handoff,
			},
			deliveries: deliveries,
		},
	}
	hub := newRelayTestServer(t, source)

	transport, err := appwire.DialWebSocket(context.Background(), "ws"+hub.URL[len("http"):]+"/rpc", hub.Client())
	if err != nil {
		t.Fatalf("dial hub rpc: %v", err)
	}
	client := appwire.NewClient(transport)
	type observedFrame struct {
		message appwire.Message
		err     error
	}
	frames := make(chan observedFrame, 3)
	client.SetOrderedFrameHandler(func(message appwire.Message, err error) {
		frames <- observedFrame{message: message, err: err}
	})
	client.Start(context.Background())
	defer client.Close()

	mustInitializeHubClient(t, client)
	if frame := <-frames; frame.err != nil || frame.message.Response == nil {
		t.Fatalf("initialize frame = %+v, want response", frame)
	}

	if _, err := client.ThreadRead(context.Background(), appwire.ThreadReadParams{
		Ref:       thread.Evener.Ref,
		Subscribe: true,
	}); err != nil {
		t.Fatalf("ThreadRead: %v", err)
	}
	response := <-frames
	if response.err != nil || response.message.Response == nil {
		t.Fatalf("first hydration frame = %+v, want matching response", response)
	}
	notification := <-frames
	if notification.err != nil || notification.message.Notification == nil {
		t.Fatalf("second hydration frame = %+v, want post-cut notification", notification)
	}
	if notification.message.Notification.Method != appwire.NotifyOverlayDelta {
		t.Fatalf("post-cut method = %q", notification.message.Notification.Method)
	}
}

func TestHubAtomicRejoinRejectsSnapshotWithoutLiveHandoff(t *testing.T) {
	thread := appwire.Thread{
		ID:     "thread-no-handoff",
		Source: "local",
		Evener: appwire.EvenerThread{Ref: "local:thread-no-handoff"},
	}
	lease := &scriptedRelaySessionLease{
		readResult: appsource.RelayReadResult{
			Response: appwire.ThreadReadResponse{Thread: thread},
		},
		deliveries: make(chan appsource.RelayDelivery),
	}
	source := &relaySessionTestSource{
		thread: thread,
		lease:  lease,
	}
	relays := newHubRelay(
		appserver.NewServer(appserver.ServerConfig{ServerName: "relay-test", SourceID: "local"}),
		hubcore.WebConfig{},
		appsource.NewRegistry(),
	)

	_, err := relays.readThread(context.Background(), source, appwire.ThreadReadParams{
		Ref:       thread.Evener.Ref,
		Subscribe: true,
	})
	if err == nil {
		t.Fatal("atomic ThreadRead accepted a snapshot without a live subscribed continuation")
	}
}

func TestHubAtomicRejoinDoesNotConfirmSnapshotWhenLiveHandoffCannotPrepare(t *testing.T) {
	thread := appwire.Thread{
		ID:        "thread-stale-handoff",
		SessionID: "thread-stale-handoff",
		Source:    "local",
		Evener:    appwire.EvenerThread{Ref: "local:thread-stale-handoff"},
	}
	handoff := &recordingRelayHandoff{
		committed: make(chan struct{}),
		aborted:   make(chan struct{}),
		stale:     true,
	}
	lease := &scriptedRelaySessionLease{
		readResult: appsource.RelayReadResult{
			Response: appwire.ThreadReadResponse{Thread: thread},
			Handoff:  handoff,
		},
		deliveries: make(chan appsource.RelayDelivery),
	}
	source := &relaySessionTestSource{
		thread: thread,
		lease:  lease,
	}
	sources := appsource.NewRegistry()
	sources.Add(source)
	appServer := newHubAppServer(testWebConfig(t, hubcore.WebConfig{}), sources)
	hub := httptest.NewServer(http.HandlerFunc(appServer.ServeWebSocket))
	defer hub.Close()

	client := dialHubRPCInitialized(t, hub)
	if _, err := client.ThreadRead(context.Background(), appwire.ThreadReadParams{
		Ref:       thread.Evener.Ref,
		Subscribe: true,
	}); err == nil {
		t.Fatal("thread/read confirmed a snapshot after its live handoff could not be prepared")
	}
	if got := appServer.SubscriberCount("local:" + thread.ID); got != 0 {
		t.Fatalf("subscriber count after failed handoff = %d, want capture withdrawn", got)
	}
	select {
	case <-handoff.aborted:
	default:
		t.Fatal("stale handoff was not aborted")
	}
	select {
	case <-handoff.committed:
		t.Fatal("stale handoff committed")
	default:
	}
}

func TestHubAtomicRejoinCaptureFailureAbortsPreparedHandoff(t *testing.T) {
	handoff := &recordingRelayHandoff{committed: make(chan struct{}), aborted: make(chan struct{})}
	read := &hubThreadReadResult{
		response: appwire.ThreadReadResponse{Thread: appwire.Thread{
			ID:     "thread-no-response-connection",
			Source: "local",
			Evener: appwire.EvenerThread{Ref: "local:thread-no-response-connection"},
		}},
		handoff: handoff,
	}
	relays := newHubRelay(
		appserver.NewServer(appserver.ServerConfig{ServerName: "relay-test", SourceID: "local"}),
		hubcore.WebConfig{},
		appsource.NewRegistry(),
	)

	if relays.captureThreadRead(context.Background(), appwire.ThreadReadParams{
		Ref:       read.response.Thread.Evener.Ref,
		Subscribe: true,
	}, read) {
		t.Fatal("capture without a downstream response connection succeeded")
	}
	select {
	case <-handoff.aborted:
	default:
		t.Fatal("failed downstream capture did not abort its prepared actor handoff")
	}
	select {
	case <-handoff.committed:
		t.Fatal("failed downstream capture committed its actor handoff")
	default:
	}
}

func TestHubTurnStartPreparesCanonicalRelaySession(t *testing.T) {
	thread := appwire.Thread{
		ID:     "thread-turn-start",
		Source: "local",
		Evener: appwire.EvenerThread{Ref: "local:thread-turn-start"},
	}
	handoff := &guardedRelayHandoff{prepareAllowed: true, commitAllowed: true}
	lease := &scriptedRelaySessionLease{
		readResult: appsource.RelayReadResult{
			Response: appwire.ThreadReadResponse{Thread: thread},
			Handoff:  handoff,
		},
		deliveries: make(chan appsource.RelayDelivery),
	}
	source := &relaySessionTestSource{
		thread: thread,
		lease:  lease,
	}
	relays := newHubRelay(
		appserver.NewServer(appserver.ServerConfig{ServerName: "relay-test", SourceID: "local"}),
		hubcore.WebConfig{RelayHooks: hubcore.RelayLifecycleHooks{
			RegisterSubscription: func(context.Context, string, bool) bool {
				if !handoff.isPrepared() {
					t.Error("downstream subscription registered before the live continuation was prepared")
				}
				return true
			},
		}},
		appsource.NewRegistry(),
	)

	if _, err := relays.startTurn(context.Background(), source, appwire.TurnStartParams{
		Ref:              thread.Evener.Ref,
		ThreadID:         thread.ID,
		ClientMutationID: "mutation-turn-start",
		Input:            []appwire.InputItem{{Type: "text", Text: "continue"}},
	}); err != nil {
		t.Fatalf("startTurn: %v", err)
	}
	if source.legacyReadCallCount() != 0 || source.legacySubscribeCallCount() != 0 {
		t.Fatalf(
			"legacy LocalDaemon relay calls: read=%d subscribe=%d, want neither",
			source.legacyReadCallCount(),
			source.legacySubscribeCallCount(),
		)
	}
	if lease.readCallCount() != 1 || lease.listenCallCount() != 1 {
		t.Fatalf("RelaySession calls: Read=%d Listen=%d, want one canonical feed", lease.readCallCount(), lease.listenCallCount())
	}
	if prepareCalls, commitCalls, abortCalls := handoff.callCounts(); prepareCalls != 1 || commitCalls != 1 || abortCalls != 0 {
		t.Fatalf(
			"handoff calls: Prepare=%d Commit=%d Abort=%d, want Prepare=1 Commit=1 Abort=0",
			prepareCalls,
			commitCalls,
			abortCalls,
		)
	}
}

func TestHubTurnStartStopsBeforeMutationWhenRelayHandoffCannotCommit(t *testing.T) {
	for _, test := range []struct {
		name           string
		prepareAllowed bool
		commitAllowed  bool
		wantRegistered bool
	}{
		{name: "prepare fails", commitAllowed: true},
		{name: "commit fails", prepareAllowed: true, wantRegistered: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			thread := appwire.Thread{
				ID:     "thread-turn-start-failed-handoff",
				Source: "local",
				Evener: appwire.EvenerThread{Ref: "local:thread-turn-start-failed-handoff"},
			}
			handoff := &guardedRelayHandoff{
				prepareAllowed: test.prepareAllowed,
				commitAllowed:  test.commitAllowed,
			}
			lease := &scriptedRelaySessionLease{
				readResult: appsource.RelayReadResult{
					Response: appwire.ThreadReadResponse{Thread: thread},
					Handoff:  handoff,
				},
				deliveries: make(chan appsource.RelayDelivery),
			}
			source := &relaySessionTestSource{
				thread: thread,
				lease:  lease,
			}
			registered := false
			relays := newHubRelay(
				appserver.NewServer(appserver.ServerConfig{ServerName: "relay-test", SourceID: "local"}),
				hubcore.WebConfig{RelayHooks: hubcore.RelayLifecycleHooks{
					RegisterSubscription: func(context.Context, string, bool) bool {
						registered = true
						return true
					},
				}},
				appsource.NewRegistry(),
			)

			if _, err := relays.startTurn(context.Background(), source, appwire.TurnStartParams{
				Ref:              thread.Evener.Ref,
				ThreadID:         thread.ID,
				ClientMutationID: "mutation-failed-handoff",
				Input:            []appwire.InputItem{{Type: "text", Text: "must not run"}},
			}); err == nil {
				t.Fatal("turn/start succeeded without a committed live relay continuation")
			}
			if registered != test.wantRegistered {
				t.Fatalf("downstream subscription registered = %t, want %t", registered, test.wantRegistered)
			}
			if got := source.startTurnCallCount(); got != 0 {
				t.Fatalf("upstream turn/start calls = %d, want 0", got)
			}
			prepareCalls, commitCalls, abortCalls := handoff.callCounts()
			if prepareCalls != 1 {
				t.Fatalf("Prepare calls = %d, want 1", prepareCalls)
			}
			if test.prepareAllowed && commitCalls != 1 {
				t.Fatalf("Commit calls = %d, want 1", commitCalls)
			}
			wantAbortCalls := 1
			if test.prepareAllowed {
				wantAbortCalls = 0
			}
			if abortCalls != wantAbortCalls {
				t.Fatalf("Abort calls = %d, want %d after failed handoff", abortCalls, wantAbortCalls)
			}
		})
	}
}

func TestHubLifecycleRelaySetupUsesCanonicalRelaySession(t *testing.T) {
	thread := appwire.Thread{
		ID:     "thread-lifecycle",
		Source: "local",
		Evener: appwire.EvenerThread{Ref: "local:thread-lifecycle"},
	}
	handoff := &guardedRelayHandoff{prepareAllowed: true, commitAllowed: true}
	lease := &scriptedRelaySessionLease{
		readResult: appsource.RelayReadResult{
			Response: appwire.ThreadReadResponse{Thread: thread},
			Handoff:  handoff,
		},
		deliveries: make(chan appsource.RelayDelivery),
	}
	source := &relaySessionTestSource{
		thread: thread,
		lease:  lease,
	}
	sources := appsource.NewRegistry()
	sources.Add(source)
	relays := newHubRelay(
		appserver.NewServer(appserver.ServerConfig{ServerName: "relay-test", SourceID: "local"}),
		hubcore.WebConfig{},
		sources,
	)

	if err := relays.startRelayForThread(context.Background(), thread); err != nil {
		t.Fatalf("startRelayForThread: %v", err)
	}
	if source.legacyReadCallCount() != 0 || source.legacySubscribeCallCount() != 0 {
		t.Fatalf(
			"legacy LocalDaemon relay calls: read=%d subscribe=%d, want neither",
			source.legacyReadCallCount(),
			source.legacySubscribeCallCount(),
		)
	}
	if lease.readCallCount() != 1 || lease.listenCallCount() != 1 {
		t.Fatalf("RelaySession calls: Read=%d Listen=%d, want one canonical feed", lease.readCallCount(), lease.listenCallCount())
	}
	if prepareCalls, commitCalls, abortCalls := handoff.callCounts(); prepareCalls != 1 || commitCalls != 1 || abortCalls != 0 {
		t.Fatalf(
			"handoff calls: Prepare=%d Commit=%d Abort=%d, want Prepare=1 Commit=1 Abort=0",
			prepareCalls,
			commitCalls,
			abortCalls,
		)
	}
}

func TestHubRelayIdleRetirementYieldsToConcurrentActorCommand(t *testing.T) {
	previousInterval := hubRelayIdleInterval
	hubRelayIdleInterval = time.Millisecond
	t.Cleanup(func() {
		hubRelayIdleInterval = previousInterval
	})

	thread := appwire.Thread{
		ID:     "thread-idle-command",
		Source: "local",
		Evener: appwire.EvenerThread{Ref: "local:thread-idle-command"},
	}
	handoff := &recordingRelayHandoff{committed: make(chan struct{}), aborted: make(chan struct{})}
	lease := &scriptedRelaySessionLease{
		readResult: appsource.RelayReadResult{
			Response: appwire.ThreadReadResponse{Thread: thread},
			Handoff:  handoff,
		},
		deliveries: make(chan appsource.RelayDelivery),
	}
	source := &relaySessionTestSource{
		thread: thread,
		lease:  lease,
	}
	idleEntered := make(chan struct{})
	releaseIdle := make(chan struct{})
	var idleOnce sync.Once
	relays := newHubRelay(
		appserver.NewServer(appserver.ServerConfig{ServerName: "relay-test", SourceID: "local"}),
		hubcore.WebConfig{RelayHooks: hubcore.RelayLifecycleHooks{
			IdleExit: func(string) {
				idleOnce.Do(func() {
					close(idleEntered)
					<-releaseIdle
				})
			},
		}},
		appsource.NewRegistry(),
	)
	params := appwire.ThreadReadParams{Ref: thread.Evener.Ref, Subscribe: true}
	first, err := relays.readThread(context.Background(), source, params)
	if err != nil {
		t.Fatalf("first readThread: %v", err)
	}
	first.finish(true)
	<-idleEntered

	second, err := relays.readThread(context.Background(), source, params)
	if err != nil {
		close(releaseIdle)
		t.Fatalf("second readThread: %v", err)
	}
	if got := lease.listenCallCount(); got != 1 {
		close(releaseIdle)
		t.Fatalf("RelaySession Listen calls = %d, want the in-flight command to retain the existing Hub owner", got)
	}
	close(releaseIdle)
	acknowledged := make(chan struct{})
	lease.deliveries <- appsource.RelayDelivery{
		Notification: appwire.Notification{
			Method: appwire.NotifyOverlayDelta,
			Params: testRawJSON(t, appwire.OverlayDeltaParams{
				Ref: thread.Evener.Ref, ThreadID: thread.ID, Delta: "live",
			}),
		},
		Acknowledge: func() { close(acknowledged) },
	}
	<-acknowledged // The same fanout goroutine has completed final idle revalidation.
	if got := lease.closeCallCount(); got != 0 {
		t.Fatalf("lease closes while command ownership is held across final revalidation = %d, want 0", got)
	}
	second.finish(true)
}

func TestHubRelayIdleRetirementYieldsToSubscriptionAtCaptureBoundary(t *testing.T) {
	previousInterval := hubRelayIdleInterval
	hubRelayIdleInterval = time.Millisecond
	t.Cleanup(func() { hubRelayIdleInterval = previousInterval })

	thread := appwire.Thread{
		ID:     "thread-idle-subscribe",
		Source: "local",
		Evener: appwire.EvenerThread{Ref: "local:thread-idle-subscribe"},
	}
	lease := &scriptedRelaySessionLease{
		readResult: appsource.RelayReadResult{
			Response: appwire.ThreadReadResponse{Thread: thread},
			Handoff:  &guardedRelayHandoff{prepareAllowed: true, commitAllowed: true},
		},
		deliveries: make(chan appsource.RelayDelivery),
	}
	source := &relaySessionTestSource{thread: thread, lease: lease}
	sources := appsource.NewRegistry()
	sources.Add(source)
	idleEntered := make(chan struct{})
	releaseIdle := make(chan struct{})
	var idleOnce sync.Once
	appServer := newHubAppServer(testWebConfig(t, hubcore.WebConfig{
		RelayHooks: hubcore.RelayLifecycleHooks{
			IdleExit: func(string) {
				idleOnce.Do(func() {
					close(idleEntered)
					<-releaseIdle
				})
			},
		},
	}), sources)
	hub := httptest.NewServer(http.HandlerFunc(appServer.ServeWebSocket))
	defer hub.Close()

	initial := dialHubRPC(t, hub)
	mustInitializeHubClient(t, initial)
	if _, err := initial.ThreadRead(context.Background(), appwire.ThreadReadParams{Ref: thread.Evener.Ref, Subscribe: true}); err != nil {
		t.Fatalf("initial ThreadRead: %v", err)
	}
	if _, err := initial.ThreadUnsubscribe(context.Background(), appwire.ThreadUnsubscribeParams{Ref: thread.Evener.Ref}); err != nil {
		t.Fatalf("initial ThreadUnsubscribe: %v", err)
	}
	<-idleEntered

	subscribeAtGate := make(chan struct{})
	releaseSubscription := make(chan struct{})
	var gateOnce sync.Once
	appServer.SetBeforeSubscriptionGate(func() {
		gateOnce.Do(func() {
			close(subscribeAtGate)
			<-releaseSubscription
		})
	})
	rejoin := dialHubRPC(t, hub)
	defer rejoin.Close()
	mustInitializeHubClient(t, rejoin)
	rejoinResult := make(chan error, 1)
	go func() {
		_, err := rejoin.ThreadRead(context.Background(), appwire.ThreadReadParams{Ref: thread.Evener.Ref, Subscribe: true})
		rejoinResult <- err
	}()
	<-subscribeAtGate
	close(releaseIdle)
	close(releaseSubscription)
	if err := <-rejoinResult; err != nil {
		t.Fatalf("rejoin ThreadRead: %v", err)
	}
	if got := lease.listenCallCount(); got != 1 {
		t.Fatalf("RelaySession Listen calls = %d, want the boundary subscription to retain the existing listener", got)
	}
	if got := lease.closeCallCount(); got != 0 {
		t.Fatalf("lease closes = %d, want 0 after boundary subscription wins revalidation", got)
	}
	initial.Close()
}

func TestHubRelayBlockedActorDoesNotBlockUnrelatedThread(t *testing.T) {
	blockedThread := appwire.Thread{
		ID:     "thread-blocked",
		Source: "local-a",
		Evener: appwire.EvenerThread{Ref: "local-a:thread-blocked"},
	}
	fastThread := appwire.Thread{
		ID:     "thread-fast",
		Source: "local-b",
		Evener: appwire.EvenerThread{Ref: "local-b:thread-fast"},
	}
	blockedReadEntered := make(chan struct{})
	releaseBlockedRead := make(chan struct{})
	blockedLease := &scriptedRelaySessionLease{
		readResult: appsource.RelayReadResult{
			Response: appwire.ThreadReadResponse{Thread: blockedThread},
			Handoff:  &recordingRelayHandoff{committed: make(chan struct{}), aborted: make(chan struct{})},
		},
		readHook: func() {
			close(blockedReadEntered)
			<-releaseBlockedRead
		},
		deliveries: make(chan appsource.RelayDelivery),
	}
	fastLease := &scriptedRelaySessionLease{
		readResult: appsource.RelayReadResult{
			Response: appwire.ThreadReadResponse{Thread: fastThread},
			Handoff:  &recordingRelayHandoff{committed: make(chan struct{}), aborted: make(chan struct{})},
		},
		deliveries: make(chan appsource.RelayDelivery),
	}
	blockedSource := &relaySessionTestSource{
		thread: blockedThread,
		id:     "local-a",
		lease:  blockedLease,
	}
	fastSource := &relaySessionTestSource{
		thread: fastThread,
		id:     "local-b",
		lease:  fastLease,
	}
	relays := newHubRelay(
		appserver.NewServer(appserver.ServerConfig{ServerName: "relay-test", SourceID: "local"}),
		hubcore.WebConfig{},
		appsource.NewRegistry(),
	)

	blockedResult := make(chan error, 1)
	go func() {
		read, err := relays.readThread(context.Background(), blockedSource, appwire.ThreadReadParams{
			Ref:       blockedThread.Evener.Ref,
			Subscribe: true,
		})
		if err == nil {
			read.finish(true)
		}
		blockedResult <- err
	}()
	<-blockedReadEntered

	fastRead, err := relays.readThread(context.Background(), fastSource, appwire.ThreadReadParams{
		Ref:       fastThread.Evener.Ref,
		Subscribe: true,
	})
	if err != nil {
		close(releaseBlockedRead)
		t.Fatalf("unrelated readThread: %v", err)
	}
	fastRead.finish(true)
	close(releaseBlockedRead)
	if err := <-blockedResult; err != nil {
		t.Fatalf("blocked readThread: %v", err)
	}
}

// The idle tick is a backstop, not a poll (see hubRelayIdleInterval's doc
// for the rationale), so the default must stay generous: this pin makes
// re-tightening it a deliberate tuning decision, not a silent one.
func TestHubRelayIdleIntervalStaysABackstop(t *testing.T) {
	if hubRelayIdleInterval < 30*time.Second {
		t.Fatalf("hubRelayIdleInterval = %v, want at least 30s: the idle tick is a backstop, not a poll", hubRelayIdleInterval)
	}
}

func TestHubRelayStaleRelayKeyReleaseDoesNotAffectReplacement(t *testing.T) {
	previousInterval := hubRelayIdleInterval
	hubRelayIdleInterval = time.Millisecond
	t.Cleanup(func() { hubRelayIdleInterval = previousInterval })

	const relayKey = "local:remapped-key"
	canonicalRef := appwire.Ref{SourceID: "local", ThreadID: "canonical-old"}
	thread := appwire.Thread{
		ID:     "remapped-key",
		Source: "local",
		Evener: appwire.EvenerThread{Ref: relayKey},
	}
	newLease := func() *scriptedRelaySessionLease {
		return &scriptedRelaySessionLease{
			readResult: appsource.RelayReadResult{
				Response: appwire.ThreadReadResponse{Thread: thread},
				Handoff:  &recordingRelayHandoff{committed: make(chan struct{}), aborted: make(chan struct{})},
			},
			deliveries: make(chan appsource.RelayDelivery),
		}
	}
	oldLease := newLease()
	oldClosed := make(chan struct{})
	oldLease.closeHook = func() { close(oldClosed) }
	staleReadEntered := make(chan struct{})
	releaseStaleRead := make(chan struct{})
	oldLease.readHook = func() {
		close(staleReadEntered)
		<-releaseStaleRead
	}
	replacementLease := newLease()
	source := &relaySessionTestSource{
		thread: thread,
		resolveRelay: func(appwire.ThreadReadParams) (appwire.Ref, error) {
			return canonicalRef, nil
		},
		acquireRelay: func(ref appwire.Ref) (appsource.RelaySessionRoutePublicationLease, error) {
			if ref.ThreadID == "canonical-old" {
				return routeAwareTestLease(oldLease), nil
			}
			return routeAwareTestLease(replacementLease), nil
		},
	}
	relays := newHubRelay(
		appserver.NewServer(appserver.ServerConfig{ServerName: "relay-test", SourceID: "local"}),
		hubcore.WebConfig{},
		appsource.NewRegistry(),
	)
	params := appwire.ThreadReadParams{Ref: relayKey, Subscribe: true}

	type readResult struct {
		read *hubThreadReadResult
		err  error
	}
	staleResult := make(chan readResult, 1)
	go func() {
		read, err := relays.readThread(context.Background(), source, params)
		staleResult <- readResult{read: read, err: err}
	}()
	<-staleReadEntered
	canonicalRef = appwire.Ref{SourceID: "local", ThreadID: "canonical-replacement"}
	replacementRead, err := relays.readThread(context.Background(), source, params)
	if err != nil {
		close(releaseStaleRead)
		t.Fatalf("replacement readThread: %v", err)
	}
	if got := source.acquireCallCount(); got != 2 {
		replacementRead.finish(false)
		close(releaseStaleRead)
		t.Fatalf("relay acquisitions = %d, want replacement canonical handle", got)
	}
	oldDeliveryAcknowledged := make(chan struct{})
	oldDeliveryAccepted := make(chan struct{})
	go func() {
		oldLease.deliveries <- appsource.RelayDelivery{
			Notification: appwire.Notification{Method: appwire.NotifyThreadStatusChanged},
			Acknowledge:  func() { close(oldDeliveryAcknowledged) },
		}
		close(oldDeliveryAccepted)
	}()
	<-oldDeliveryAccepted
	<-oldDeliveryAcknowledged
	if got := oldLease.closeCallCount(); got != 0 {
		replacementRead.finish(false)
		close(releaseStaleRead)
		t.Fatalf("displaced lease closes while its stale command remains in flight = %d, want 0", got)
	}

	close(releaseStaleRead)
	stale := <-staleResult
	if stale.err != nil {
		replacementRead.finish(false)
		t.Fatalf("stale readThread: %v", stale.err)
	}
	stale.read.finish(false)
	if got := relays.relayCommandCount(relayKey); got != 1 {
		replacementRead.finish(false)
		t.Fatalf("replacement command owners after stale release = %d, want 1", got)
	}
	select {
	case <-oldClosed:
	case <-time.After(time.Second):
		replacementRead.finish(false)
		t.Fatal("displaced canonical handle did not close after its stale command released")
	}
	replacementRead.finish(false)
}

func TestHubRelayRemapFencesOldFanoutBeforeBroadcast(t *testing.T) {
	const (
		downstreamRef = "local:publication-fence-downstream"
		oldTargetRef  = "local:publication-fence-old"
		newTargetRef  = "local:publication-fence-new"
	)
	canonicalOld := appwire.Ref{SourceID: "local", ThreadID: "publication-fence-canonical-old"}
	canonicalNew := appwire.Ref{SourceID: "local", ThreadID: "publication-fence-canonical-new"}
	newLease := func(targetRef string) *scriptedRelaySessionLease {
		return &scriptedRelaySessionLease{
			readResult: appsource.RelayReadResult{
				Response: appwire.ThreadReadResponse{Thread: appwire.Thread{
					ID: "publication-fence-downstream", Source: "local",
					Evener: appwire.EvenerThread{Ref: targetRef},
				}},
				Handoff: &guardedRelayHandoff{prepareAllowed: true, commitAllowed: true},
			},
			deliveries: make(chan appsource.RelayDelivery),
		}
	}
	oldLease := newLease(oldTargetRef)
	replacementLease := newLease(newTargetRef)
	var resolveMu sync.Mutex
	resolved := canonicalOld
	source := &relaySessionTestSource{
		resolveRelay: func(appwire.ThreadReadParams) (appwire.Ref, error) {
			resolveMu.Lock()
			defer resolveMu.Unlock()
			return resolved, nil
		},
		acquireRelay: func(ref appwire.Ref) (appsource.RelaySessionRoutePublicationLease, error) {
			if ref == canonicalOld {
				return routeAwareTestLease(oldLease), nil
			}
			return routeAwareTestLease(replacementLease), nil
		},
	}
	oldFanoutLookedUp := make(chan struct{})
	releaseOldFanout := make(chan struct{})
	var parkOnce sync.Once
	cfg := testWebConfig(t, hubcore.WebConfig{})
	cfg.RelayHooks.BeforeCanonicalPublish = func(_ string, notification appwire.Notification) {
		var params appwire.OverlayDeltaParams
		if json.Unmarshal(notification.Params, &params) != nil || params.Delta != "stale old publication" {
			return
		}
		parkOnce.Do(func() {
			close(oldFanoutLookedUp)
			<-releaseOldFanout
		})
	}
	sources := appsource.NewRegistry()
	sources.Add(source)
	appServer := newHubAppServer(cfg, sources)
	hub := httptest.NewServer(http.HandlerFunc(appServer.ServeWebSocket))
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)
	if _, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: downstreamRef, Subscribe: true}); err != nil {
		t.Fatalf("initial ThreadRead: %v", err)
	}

	oldAcknowledged := make(chan struct{})
	go func() {
		oldLease.deliveries <- appsource.RelayDelivery{
			Notification: appwire.Notification{
				Method: appwire.NotifyOverlayDelta,
				Params: testRawJSON(t, appwire.OverlayDeltaParams{
					Ref: oldTargetRef, ThreadID: "publication-fence-old", Delta: "stale old publication",
				}),
			},
			Acknowledge: func() { close(oldAcknowledged) },
		}
	}()
	<-oldFanoutLookedUp

	resolveMu.Lock()
	resolved = canonicalNew
	resolveMu.Unlock()
	replacementResult := make(chan error, 1)
	go func() {
		_, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{
			Ref: downstreamRef, Subscribe: true, ReplaceSubscription: true,
		})
		replacementResult <- err
	}()
	select {
	case err := <-replacementResult:
		if err != nil {
			close(releaseOldFanout)
			t.Fatalf("replacement ThreadRead: %v", err)
		}
	case <-time.After(time.Second):
		close(releaseOldFanout)
		t.Fatal("replacement ownership did not publish while old fanout was parked before publication entry")
	}
	close(releaseOldFanout)
	<-oldAcknowledged

	liveAcknowledged := make(chan struct{})
	replacementLease.deliveries <- appsource.RelayDelivery{
		Notification: appwire.Notification{
			Method: appwire.NotifyOverlayDelta,
			Params: testRawJSON(t, appwire.OverlayDeltaParams{
				Ref: newTargetRef, ThreadID: "publication-fence-new", Delta: "live replacement publication",
			}),
		},
		Acknowledge: func() { close(liveAcknowledged) },
	}
	select {
	case notification := <-client.Notifications():
		var params appwire.OverlayDeltaParams
		if err := json.Unmarshal(notification.Params, &params); err != nil {
			t.Fatal(err)
		}
		if params.Delta != "live replacement publication" {
			t.Fatalf("first post-remap publication = %q, want replacement frame; displaced listener broadcast stale ownership", params.Delta)
		}
	case <-time.After(time.Second):
		t.Fatal("replacement publication did not reach the downstream subscriber")
	}
	<-liveAcknowledged
}

func TestHubRelayCanceledRemapStopsWaitingForPublicationDrain(t *testing.T) {
	const (
		relayKey  = "local:publication-drain-cancel"
		oldTarget = "local:publication-drain-cancel-old"
		newTarget = "local:publication-drain-cancel-new"
	)
	canonicalOld := appwire.Ref{SourceID: "local", ThreadID: "publication-drain-owner-old"}
	canonicalNew := appwire.Ref{SourceID: "local", ThreadID: "publication-drain-owner-new"}
	resultFor := func(target string) appsource.RelayReadResult {
		return appsource.RelayReadResult{
			Response: appwire.ThreadReadResponse{Thread: appwire.Thread{
				ID: "publication-drain-cancel", Source: "local", Evener: appwire.EvenerThread{Ref: target},
			}},
			Handoff: &guardedRelayHandoff{prepareAllowed: true, commitAllowed: true},
		}
	}
	oldLease := &scriptedRelaySessionLease{readResult: resultFor(oldTarget), deliveries: make(chan appsource.RelayDelivery)}
	newLease := &scriptedRelaySessionLease{readResult: resultFor(newTarget), deliveries: make(chan appsource.RelayDelivery)}
	var resolveMu sync.Mutex
	resolved := canonicalOld
	source := &relaySessionTestSource{
		resolveRelay: func(appwire.ThreadReadParams) (appwire.Ref, error) {
			resolveMu.Lock()
			defer resolveMu.Unlock()
			return resolved, nil
		},
		acquireRelay: func(ref appwire.Ref) (appsource.RelaySessionRoutePublicationLease, error) {
			if ref == canonicalOld {
				return routeAwareTestLease(oldLease), nil
			}
			return routeAwareTestLease(newLease), nil
		},
	}
	publicationEntered := make(chan struct{})
	releasePublication := make(chan struct{})
	var entryOnce sync.Once
	cfg := hubcore.WebConfig{}
	cfg.RelayHooks.AfterCanonicalPublishEntry = func(_ string, notification appwire.Notification) {
		var params appwire.OverlayDeltaParams
		if json.Unmarshal(notification.Params, &params) != nil || params.Delta != "hold old publication" {
			return
		}
		entryOnce.Do(func() {
			close(publicationEntered)
			<-releasePublication
		})
	}
	relays := newHubRelay(
		appserver.NewServer(appserver.ServerConfig{ServerName: "publication-drain-cancel", SourceID: "local"}),
		cfg, appsource.NewRegistry(),
	)
	initial, err := relays.readThread(t.Context(), source, appwire.ThreadReadParams{Ref: relayKey, Subscribe: true})
	if err != nil {
		t.Fatal(err)
	}
	initial.finish(false)
	oldAcknowledged := make(chan struct{})
	go func() {
		oldLease.deliveries <- appsource.RelayDelivery{
			Notification: appwire.Notification{
				Method: appwire.NotifyOverlayDelta,
				Params: testRawJSON(t, appwire.OverlayDeltaParams{Ref: oldTarget, Delta: "hold old publication"}),
			},
			Acknowledge: func() { close(oldAcknowledged) },
		}
	}()
	<-publicationEntered
	resolveMu.Lock()
	resolved = canonicalNew
	resolveMu.Unlock()
	drainWait := make(chan struct{})
	var drainOnce sync.Once
	restoreWait := installObserveHubRelayWait(func() { drainOnce.Do(func() { close(drainWait) }) })
	t.Cleanup(restoreWait)
	readCtx, cancelRead := context.WithCancel(t.Context())
	result := make(chan error, 1)
	go func() {
		read, err := relays.readThread(readCtx, source, appwire.ThreadReadParams{Ref: relayKey, Subscribe: true})
		if read != nil {
			read.finish(false)
		}
		result <- err
	}()
	<-drainWait
	cancelRead()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			close(releasePublication)
			t.Fatalf("canceled remap error = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		close(releasePublication)
		<-result
		t.Fatal("canceled remap remained blocked on displaced publication drain")
	}
	if got := newLease.closeCallCount(); got != 1 {
		close(releasePublication)
		t.Fatalf("canceled unpublished replacement lease closes = %d, want 1", got)
	}
	close(releasePublication)
	<-oldAcknowledged
	if !relays.relayPublished(relayKey) {
		t.Fatal("canceled replacement retired the still-current displaced generation")
	}
	if got := relays.relayCommandCount(relayKey); got != 0 {
		t.Fatalf("commands after canceled publication drain = %d, want 0", got)
	}
}

func TestHubRelayRouteCallbackPanicRestoresDisplacedOwnershipAndReleasesCommand(t *testing.T) {
	const relayKey = "local:hub-route-panic"
	canonicalOld := appwire.Ref{SourceID: "local", ThreadID: "hub-route-panic-old"}
	canonicalNew := appwire.Ref{SourceID: "local", ThreadID: "hub-route-panic-new"}
	resultFor := func(target string) appsource.RelayReadResult {
		return appsource.RelayReadResult{
			Response: appwire.ThreadReadResponse{Thread: appwire.Thread{
				ID: "hub-route-panic", Source: "local", Evener: appwire.EvenerThread{Ref: target},
			}},
			Handoff: &guardedRelayHandoff{prepareAllowed: true, commitAllowed: true},
		}
	}
	oldLease := &scriptedRelaySessionLease{readResult: resultFor(relayKey), deliveries: make(chan appsource.RelayDelivery)}
	newLease := &scriptedRelaySessionLease{readResult: resultFor("local:hub-route-panic-new-target"), deliveries: make(chan appsource.RelayDelivery)}
	var resolveMu sync.Mutex
	resolved := canonicalOld
	source := &relaySessionTestSource{
		resolveRelay: func(appwire.ThreadReadParams) (appwire.Ref, error) {
			resolveMu.Lock()
			defer resolveMu.Unlock()
			return resolved, nil
		},
		acquireRelay: func(ref appwire.Ref) (appsource.RelaySessionRoutePublicationLease, error) {
			if ref == canonicalOld {
				return routeAwareTestLease(oldLease), nil
			}
			return routeAwareTestLease(newLease), nil
		},
	}
	publicationEntered := make(chan struct{})
	restoredRouteEntered := make(chan struct{})
	releasePublication := make(chan struct{})
	var entryOnce sync.Once
	var restoredOnce sync.Once
	cfg := hubcore.WebConfig{}
	cfg.RelayHooks.AfterCanonicalPublishEntry = func(_ string, notification appwire.Notification) {
		switch notification.Method {
		case "review/hold":
			entryOnce.Do(func() {
				close(publicationEntered)
				<-releasePublication
			})
		case "review/restored":
			restoredOnce.Do(func() { close(restoredRouteEntered) })
		}
	}
	relays := newHubRelay(
		appserver.NewServer(appserver.ServerConfig{ServerName: "hub-route-panic", SourceID: "local"}),
		cfg, appsource.NewRegistry(),
	)
	initial, err := relays.readThread(t.Context(), source, appwire.ThreadReadParams{Ref: relayKey, Subscribe: true})
	if err != nil {
		t.Fatal(err)
	}
	initial.finish(false)
	heldAcknowledged := make(chan struct{})
	go func() {
		oldLease.deliveries <- appsource.RelayDelivery{
			Notification: appwire.Notification{Method: "review/hold", Params: []byte(`{"ref":"local:hub-route-panic"}`)},
			Acknowledge:  func() { close(heldAcknowledged) },
		}
	}()
	<-publicationEntered
	resolveMu.Lock()
	resolved = canonicalNew
	resolveMu.Unlock()
	restoreWait := installObserveHubRelayWait(func() { panic("route drain observer panic") })
	t.Cleanup(restoreWait)
	recovered := make(chan any, 1)
	go func() {
		defer func() { recovered <- recover() }()
		_, _ = relays.readThread(t.Context(), source, appwire.ThreadReadParams{Ref: relayKey, Subscribe: true})
	}()
	if got := <-recovered; got == nil {
		close(releasePublication)
		t.Fatal("replacement route callback did not re-panic")
	}
	restoreWait()
	if got := relays.relayCommandCount(relayKey); got != 0 {
		close(releasePublication)
		t.Fatalf("hub command ownership leaked after route callback panic: %d", got)
	}
	if got := newLease.closeCallCount(); got != 1 {
		close(releasePublication)
		t.Fatalf("panicked unpublished replacement lease closes = %d, want 1", got)
	}
	close(releasePublication)
	<-heldAcknowledged
	if !relays.relayPublished(relayKey) {
		t.Fatal("route callback panic retired the displaced published generation")
	}
	restoredAcknowledged := make(chan struct{})
	oldLease.deliveries <- appsource.RelayDelivery{
		Notification: appwire.Notification{Method: "review/restored", Params: []byte(`{"ref":"local:hub-route-panic"}`)},
		Acknowledge:  func() { close(restoredAcknowledged) },
	}
	select {
	case <-restoredRouteEntered:
	case <-time.After(time.Second):
		t.Fatal("displaced target route was not restored after route callback panic")
	}
	<-restoredAcknowledged
}

type cancelAfterRoutePublicationLease struct {
	*scriptedRelaySessionLease
	published   chan struct{}
	allowReturn chan struct{}
}

func (l *cancelAfterRoutePublicationLease) ReadWithRoutePublication(
	ctx context.Context,
	params appwire.ThreadReadParams,
	routes *appsource.RelayRoutePublication,
) (appsource.RelayReadResult, error) {
	if routes != nil && routes.Begin != nil {
		routes.Begin()
	}
	result, err := l.Read(ctx, params)
	if err != nil {
		return result, err
	}
	if err := routes.Publish(ctx, result.Response.Thread); err != nil {
		return appsource.RelayReadResult{}, err
	}
	close(l.published)
	<-l.allowReturn
	return result, nil
}

func TestHubRelayPostReadFailureAbortsReturnedHandoffBeforeRelease(t *testing.T) {
	t.Run("canceled idempotent verification", func(t *testing.T) {
		const relayKey = "local:abort-canceled-verification"
		canonical := appwire.Ref{SourceID: "local", ThreadID: "abort-canceled-verification"}
		handoff := &guardedRelayHandoff{prepareAllowed: true, commitAllowed: true}
		base := &scriptedRelaySessionLease{
			readResult: appsource.RelayReadResult{
				Response: appwire.ThreadReadResponse{Thread: appwire.Thread{
					ID: canonical.ThreadID, Source: canonical.SourceID, Evener: appwire.EvenerThread{Ref: relayKey},
				}},
				Handoff: handoff,
			},
			deliveries: make(chan appsource.RelayDelivery),
		}
		lease := &cancelAfterRoutePublicationLease{
			scriptedRelaySessionLease: base,
			published:                 make(chan struct{}),
			allowReturn:               make(chan struct{}),
		}
		source := &relaySessionTestSource{
			resolveRelay: func(appwire.ThreadReadParams) (appwire.Ref, error) { return canonical, nil },
			acquireRelay: func(appwire.Ref) (appsource.RelaySessionRoutePublicationLease, error) { return lease, nil },
		}
		relays := newHubRelay(
			appserver.NewServer(appserver.ServerConfig{ServerName: "abort-canceled-verification", SourceID: "local"}),
			hubcore.WebConfig{}, appsource.NewRegistry(),
		)
		ctx, cancel := context.WithCancel(t.Context())
		result := make(chan error, 1)
		go func() {
			read, err := relays.readThread(ctx, source, appwire.ThreadReadParams{Ref: relayKey, Subscribe: true})
			if read != nil {
				read.finish(false)
			}
			result <- err
		}()
		<-lease.published
		cancel()
		close(lease.allowReturn)
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled verification error = %v, want context.Canceled", err)
		}
		_, commits, aborts := handoff.callCounts()
		if commits != 0 || aborts != 1 {
			t.Fatalf("returned handoff terminal calls after canceled verification: commits=%d aborts=%d, want 0/1", commits, aborts)
		}
		if got := relays.relayCommandCount(relayKey); got != 0 {
			t.Fatalf("commands after canceled verification = %d, want 0", got)
		}
	})

	t.Run("Read result with error", func(t *testing.T) {
		const relayKey = "local:abort-read-error"
		readErr := errors.New("read returned a handoff and error")
		handoff := &guardedRelayHandoff{prepareAllowed: true, commitAllowed: true}
		lease := &scriptedRelaySessionLease{
			readResult: appsource.RelayReadResult{
				Response: appwire.ThreadReadResponse{Thread: appwire.Thread{ID: "abort-read-error", Source: "local", Evener: appwire.EvenerThread{Ref: relayKey}}},
				Handoff:  handoff,
			},
			readErr:    readErr,
			deliveries: make(chan appsource.RelayDelivery),
		}
		source := &relaySessionTestSource{lease: lease}
		relays := newHubRelay(
			appserver.NewServer(appserver.ServerConfig{ServerName: "abort-read-error", SourceID: "local"}),
			hubcore.WebConfig{}, appsource.NewRegistry(),
		)
		read, err := relays.readThread(t.Context(), source, appwire.ThreadReadParams{Ref: relayKey, Subscribe: true})
		if read != nil || !errors.Is(err, readErr) {
			t.Fatalf("read result/error = %#v / %v, want nil / %v", read, err, readErr)
		}
		_, commits, aborts := handoff.callCounts()
		if commits != 0 || aborts != 1 {
			t.Fatalf("returned handoff terminal calls after Read error: commits=%d aborts=%d, want 0/1", commits, aborts)
		}
		if got := relays.relayCommandCount(relayKey); got != 0 {
			t.Fatalf("commands after Read error = %d, want 0", got)
		}
	})
}

func TestHubRelayUnknownTargetDoesNotHeadOfLineBlockKnownDelivery(t *testing.T) {
	const relayKey = "local:review-hol"
	thread := appwire.Thread{ID: "review-hol", Source: "local", Evener: appwire.EvenerThread{Ref: relayKey}}
	secondEntered := make(chan struct{})
	releaseSecond := make(chan struct{})
	var readsMu sync.Mutex
	reads := 0
	deliveries := make(chan appsource.RelayDelivery, 2)
	lease := &scriptedRelaySessionLease{
		readFunc: func(appwire.ThreadReadParams) (appsource.RelayReadResult, error) {
			readsMu.Lock()
			reads++
			call := reads
			readsMu.Unlock()
			if call == 2 {
				close(secondEntered)
				<-releaseSecond
			}
			return appsource.RelayReadResult{
				Response: appwire.ThreadReadResponse{Thread: thread},
				Handoff:  &guardedRelayHandoff{prepareAllowed: true, commitAllowed: true},
			}, nil
		},
		deliveries: deliveries,
	}
	source := &relaySessionTestSource{lease: lease}
	relays := newHubRelay(
		appserver.NewServer(appserver.ServerConfig{ServerName: "review", SourceID: "local"}),
		hubcore.WebConfig{},
		appsource.NewRegistry(),
	)
	first, err := relays.readThread(t.Context(), source, appwire.ThreadReadParams{Ref: relayKey, Subscribe: true})
	if err != nil {
		t.Fatal(err)
	}
	first.finish(false)
	type outcome struct {
		read *hubThreadReadResult
		err  error
	}
	secondResult := make(chan outcome, 1)
	go func() {
		read, err := relays.readThread(t.Context(), source, appwire.ThreadReadParams{Ref: relayKey, Subscribe: true})
		secondResult <- outcome{read: read, err: err}
	}()
	<-secondEntered
	waitEntered := make(chan struct{})
	var waitOnce sync.Once
	restoreWait := installObserveHubRelayWait(func() { waitOnce.Do(func() { close(waitEntered) }) })
	t.Cleanup(restoreWait)
	unknownAck := make(chan struct{})
	deliveries <- appsource.RelayDelivery{
		Notification: appwire.Notification{Method: appwire.NotifyOverlayDelta, Params: []byte(`{"ref":"local:foreign"}`)},
		Acknowledge:  func() { close(unknownAck) },
	}
	<-waitEntered
	knownAck := make(chan struct{})
	deliveries <- appsource.RelayDelivery{
		Notification: appwire.Notification{Method: appwire.NotifyOverlayDelta, Params: []byte(`{"ref":"local:review-hol"}`)},
		Acknowledge:  func() { close(knownAck) },
	}
	select {
	case <-knownAck:
	case <-time.After(time.Second):
		close(releaseSecond)
		t.Fatal("known delivery remained behind unrelated pending target")
	}
	select {
	case <-unknownAck:
		close(releaseSecond)
		t.Fatal("unresolved target was acknowledged before the pending Read published routes")
	default:
	}
	close(releaseSecond)
	second := <-secondResult
	if second.err != nil {
		t.Fatal(second.err)
	}
	second.read.finish(false)
	<-unknownAck
}

func TestHubRelayPendingTargetPreservesOrderWhileKnownTargetProgresses(t *testing.T) {
	const (
		rootRef      = "local:pending-order-root"
		childRef     = "local:pending-order-child"
		childTarget  = "local:pending-order-authoritative-child"
		canonicalRef = "local:pending-order-canonical"
	)
	childEntered := make(chan struct{})
	releaseChild := make(chan struct{})
	lease := &scriptedRelaySessionLease{
		readFunc: func(params appwire.ThreadReadParams) (appsource.RelayReadResult, error) {
			threadRef := rootRef
			if params.Ref == childRef {
				close(childEntered)
				<-releaseChild
				threadRef = childTarget
			}
			parsed, err := appwire.ParseRef(params.Ref)
			if err != nil {
				return appsource.RelayReadResult{}, err
			}
			return appsource.RelayReadResult{
				Response: appwire.ThreadReadResponse{Thread: appwire.Thread{
					ID: parsed.ThreadID, Source: parsed.SourceID, Evener: appwire.EvenerThread{Ref: threadRef},
				}},
				Handoff: &guardedRelayHandoff{prepareAllowed: true, commitAllowed: true},
			}, nil
		},
		deliveries: make(chan appsource.RelayDelivery, 3),
	}
	canonical, err := appwire.ParseRef(canonicalRef)
	if err != nil {
		t.Fatal(err)
	}
	source := &relaySessionTestSource{
		lease:        lease,
		resolveRelay: func(appwire.ThreadReadParams) (appwire.Ref, error) { return canonical, nil },
	}
	relays := newHubRelay(
		appserver.NewServer(appserver.ServerConfig{ServerName: "pending-order", SourceID: "local"}),
		hubcore.WebConfig{},
		appsource.NewRegistry(),
	)
	root, err := relays.readThread(t.Context(), source, appwire.ThreadReadParams{Ref: rootRef, Subscribe: true})
	if err != nil {
		t.Fatal(err)
	}
	root.finish(false)
	type outcome struct {
		read *hubThreadReadResult
		err  error
	}
	childResult := make(chan outcome, 1)
	go func() {
		read, err := relays.readThread(t.Context(), source, appwire.ThreadReadParams{Ref: childRef, Subscribe: true})
		childResult <- outcome{read: read, err: err}
	}()
	<-childEntered

	ackOrder := make(chan string, 2)
	for _, delta := range []string{"first", "second"} {
		lease.deliveries <- appsource.RelayDelivery{
			Notification: appwire.Notification{
				Method: appwire.NotifyOverlayDelta,
				Params: testRawJSON(t, appwire.OverlayDeltaParams{Ref: childTarget, Delta: delta}),
			},
			Acknowledge: func() { ackOrder <- delta },
		}
	}
	knownAck := make(chan struct{})
	lease.deliveries <- appsource.RelayDelivery{
		Notification: appwire.Notification{
			Method: appwire.NotifyOverlayDelta,
			Params: testRawJSON(t, appwire.OverlayDeltaParams{Ref: rootRef, Delta: "known"}),
		},
		Acknowledge: func() { close(knownAck) },
	}
	select {
	case <-knownAck:
	case <-time.After(time.Second):
		close(releaseChild)
		t.Fatal("known sibling target did not progress around pending target queue")
	}
	select {
	case got := <-ackOrder:
		close(releaseChild)
		t.Fatalf("pending target delivery %q acknowledged before route publication", got)
	default:
	}
	close(releaseChild)
	child := <-childResult
	if child.err != nil {
		t.Fatal(child.err)
	}
	child.read.finish(false)
	if got := <-ackOrder; got != "first" {
		t.Fatalf("first pending acknowledgement = %q, want first", got)
	}
	if got := <-ackOrder; got != "second" {
		t.Fatalf("second pending acknowledgement = %q, want second", got)
	}
}

func TestHubRelayPendingDeliveryLimitCleansUpOnCanonicalStop(t *testing.T) {
	const relayKey = "local:pending-limit"
	thread := appwire.Thread{ID: "pending-limit", Source: "local", Evener: appwire.EvenerThread{Ref: relayKey}}
	secondEntered := make(chan struct{})
	releaseSecond := make(chan struct{})
	var reads int
	var readsMu sync.Mutex
	lease := &scriptedRelaySessionLease{
		readFunc: func(appwire.ThreadReadParams) (appsource.RelayReadResult, error) {
			readsMu.Lock()
			reads++
			call := reads
			readsMu.Unlock()
			if call == 2 {
				close(secondEntered)
				<-releaseSecond
			}
			return appsource.RelayReadResult{
				Response: appwire.ThreadReadResponse{Thread: thread},
				Handoff:  &guardedRelayHandoff{prepareAllowed: true, commitAllowed: true},
			}, nil
		},
		deliveries: make(chan appsource.RelayDelivery),
	}
	source := &relaySessionTestSource{lease: lease}
	relays := newHubRelay(
		appserver.NewServer(appserver.ServerConfig{ServerName: "pending-limit", SourceID: "local"}),
		hubcore.WebConfig{},
		appsource.NewRegistry(),
	)
	first, err := relays.readThread(t.Context(), source, appwire.ThreadReadParams{Ref: relayKey, Subscribe: true})
	if err != nil {
		t.Fatal(err)
	}
	first.finish(false)
	type outcome struct {
		read *hubThreadReadResult
		err  error
	}
	secondResult := make(chan outcome, 1)
	go func() {
		read, err := relays.readThread(t.Context(), source, appwire.ThreadReadParams{Ref: relayKey, Subscribe: true})
		secondResult <- outcome{read: read, err: err}
	}()
	<-secondEntered
	acknowledged := make(chan int, hubRelayPendingDeliveryLimit)
	for i := range hubRelayPendingDeliveryLimit {
		proceeded := make(chan struct{})
		delivery := appsource.RelayDelivery{
			Notification: appwire.Notification{
				Method: appwire.NotifyOverlayDelta,
				Params: testRawJSON(t, map[string]any{"ref": fmt.Sprintf("local:pending-foreign-%d", i)}),
			},
			Acknowledge: func() { acknowledged <- i },
			Proceed:     func() { close(proceeded) },
		}
		go func() { lease.deliveries <- delivery }()
		select {
		case <-proceeded:
		case <-time.After(time.Second):
			close(releaseSecond)
			t.Fatalf("pending delivery %d was not transferred into the bounded queue", i)
		}
	}
	select {
	case got := <-acknowledged:
		close(releaseSecond)
		t.Fatalf("pending delivery %d acknowledged before route resolution", got)
	default:
	}
	ref, err := appwire.ParseRef(relayKey)
	if err != nil {
		t.Fatal(err)
	}
	relays.stopCanonicalRelay(ref)
	if got := lease.closeCallCount(); got != 0 {
		close(releaseSecond)
		t.Fatalf("canonical stop closed lease before pending command release: %d", got)
	}
	close(releaseSecond)
	second := <-secondResult
	if second.err != nil {
		t.Fatal(second.err)
	}
	second.read.finish(false)
	seen := make(map[int]struct{}, hubRelayPendingDeliveryLimit)
	for len(seen) < hubRelayPendingDeliveryLimit {
		select {
		case got := <-acknowledged:
			seen[got] = struct{}{}
		case <-time.After(time.Second):
			t.Fatalf("canonical cancellation acknowledged %d/%d bounded pending deliveries", len(seen), hubRelayPendingDeliveryLimit)
		}
	}
	if got := lease.closeCallCount(); got != 1 {
		t.Fatalf("lease closes after bounded pending cleanup = %d, want 1", got)
	}
}

func TestHubRelayRemapRetainsAuthoritativeRouteDuringReplacementRead(t *testing.T) {
	const (
		downstreamRef       = "local:remap-read-downstream"
		oldAuthoritativeRef = "local:remap-read-authoritative-old"
		newAuthoritativeRef = "local:remap-read-authoritative-new"
	)
	canonicalOld := appwire.Ref{SourceID: "local", ThreadID: "remap-read-old"}
	canonicalNew := appwire.Ref{SourceID: "local", ThreadID: "remap-read-new"}
	newLease := func(authoritativeRef string) *scriptedRelaySessionLease {
		return &scriptedRelaySessionLease{
			readResult: appsource.RelayReadResult{
				Response: appwire.ThreadReadResponse{Thread: appwire.Thread{
					ID: "remap-read-downstream", Source: "local",
					Evener: appwire.EvenerThread{Ref: authoritativeRef},
				}},
				Handoff: &guardedRelayHandoff{prepareAllowed: true, commitAllowed: true},
			},
			deliveries: make(chan appsource.RelayDelivery),
		}
	}
	oldLease := newLease(oldAuthoritativeRef)
	replacementLease := newLease(newAuthoritativeRef)
	replacementReadEntered := make(chan struct{})
	releaseReplacementRead := make(chan struct{})
	replacementLease.readHook = func() {
		close(replacementReadEntered)
		<-releaseReplacementRead
	}
	var resolveMu sync.Mutex
	resolved := canonicalOld
	source := &relaySessionTestSource{
		resolveRelay: func(appwire.ThreadReadParams) (appwire.Ref, error) {
			resolveMu.Lock()
			defer resolveMu.Unlock()
			return resolved, nil
		},
		acquireRelay: func(ref appwire.Ref) (appsource.RelaySessionRoutePublicationLease, error) {
			if ref == canonicalOld {
				return routeAwareTestLease(oldLease), nil
			}
			return routeAwareTestLease(replacementLease), nil
		},
	}
	sources := appsource.NewRegistry()
	sources.Add(source)
	appServer := newHubAppServer(testWebConfig(t, hubcore.WebConfig{}), sources)
	hub := httptest.NewServer(http.HandlerFunc(appServer.ServeWebSocket))
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)
	if _, err := client.ThreadRead(context.Background(), appwire.ThreadReadParams{Ref: downstreamRef, Subscribe: true}); err != nil {
		t.Fatalf("initial ThreadRead: %v", err)
	}
	resolveMu.Lock()
	resolved = canonicalNew
	resolveMu.Unlock()
	replacementResult := make(chan error, 1)
	deliveryPending := make(chan struct{})
	restoreWait := installObserveHubRelayWait(func() { close(deliveryPending) })
	t.Cleanup(restoreWait)
	go func() {
		_, err := client.ThreadRead(context.Background(), appwire.ThreadReadParams{
			Ref: downstreamRef, Subscribe: true, ReplaceSubscription: true,
		})
		replacementResult <- err
	}()
	<-replacementReadEntered
	deliveryAccepted := make(chan struct{})
	acknowledged := make(chan struct{})
	go func() {
		replacementLease.deliveries <- appsource.RelayDelivery{
			Notification: appwire.Notification{
				Method: appwire.NotifyOverlayDelta,
				Params: testRawJSON(t, appwire.OverlayDeltaParams{
					Ref: newAuthoritativeRef, ThreadID: "remap-read-authoritative-new", Delta: "during read",
				}),
			},
			Acknowledge: func() { close(acknowledged) },
		}
		close(deliveryAccepted)
	}()
	<-deliveryAccepted
	select {
	case <-deliveryPending:
	case <-time.After(time.Second):
		close(releaseReplacementRead)
		t.Fatal("changed-target notification was not held for the pending replacement generation")
	}
	select {
	case <-acknowledged:
		close(releaseReplacementRead)
		t.Fatal("changed-target notification was acknowledged before replacement routes published")
	default:
	}
	close(releaseReplacementRead)
	if err := <-replacementResult; err != nil {
		t.Fatalf("replacement ThreadRead: %v", err)
	}
	select {
	case <-acknowledged:
	case <-time.After(time.Second):
		t.Fatal("changed-target notification was not acknowledged after replacement routes published")
	}
	// The barrier rides the subscription the delta was published to, so it is
	// sequenced behind that delta even while the read's hydration still buffers
	// it; a hub-wide broadcast bypasses that sequencing.
	const barrierMethod = "test/remap-read-barrier"
	appServer.Broadcast(downstreamRef, barrierMethod, map[string]any{})
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	deltaCount := 0
deliveryLoop:
	for {
		select {
		case notification, ok := <-client.Notifications():
			if !ok {
				t.Fatal("client notification stream closed before remap-read barrier")
			}
			if notification.Method == barrierMethod {
				if deltaCount != 1 {
					t.Fatalf("changed-target notifications before remap-read barrier = %d, want 1", deltaCount)
				}
				break deliveryLoop
			}
			if notification.Method == appwire.NotifyOverlayDelta {
				var params appwire.OverlayDeltaParams
				if json.Unmarshal(notification.Params, &params) == nil && params.Delta == "during read" {
					deltaCount++
				}
			}
		case <-timer.C:
			t.Fatal("timed out waiting for remap-read delivery barrier")
		}
	}
	if got := replacementLease.listenCallCount(); got != 1 {
		t.Fatalf("replacement Listen calls = %d, want 1", got)
	}
}

func TestHubRelayRemapDoesNotStealSiblingRouteCollision(t *testing.T) {
	const (
		siblingRef     = "local:collision-sibling"
		remapRef       = "local:collision-remap"
		collisionRef   = "local:collision-authoritative"
		replacementRef = "local:collision-replacement"
	)
	canonicalA := appwire.Ref{SourceID: "local", ThreadID: "collision-canonical-a"}
	canonicalB := appwire.Ref{SourceID: "local", ThreadID: "collision-canonical-b"}
	resultFor := func(downstreamRef, authoritativeRef string) appsource.RelayReadResult {
		ref, err := appwire.ParseRef(downstreamRef)
		if err != nil {
			t.Fatal(err)
		}
		return appsource.RelayReadResult{
			Response: appwire.ThreadReadResponse{Thread: appwire.Thread{
				ID: ref.ThreadID, Source: ref.SourceID,
				Evener: appwire.EvenerThread{Ref: authoritativeRef},
			}},
			Handoff: &guardedRelayHandoff{prepareAllowed: true, commitAllowed: true},
		}
	}
	leaseA := &scriptedRelaySessionLease{
		readFunc: func(appwire.ThreadReadParams) (appsource.RelayReadResult, error) {
			return resultFor(remapRef, collisionRef), nil
		},
		deliveries: make(chan appsource.RelayDelivery),
	}
	leaseB := &scriptedRelaySessionLease{
		readFunc: func(params appwire.ThreadReadParams) (appsource.RelayReadResult, error) {
			if params.Ref == siblingRef {
				return resultFor(siblingRef, collisionRef), nil
			}
			return resultFor(remapRef, replacementRef), nil
		},
		deliveries: make(chan appsource.RelayDelivery),
	}
	var resolveMu sync.Mutex
	remapCanonical := canonicalA
	source := &relaySessionTestSource{
		resolveRelay: func(params appwire.ThreadReadParams) (appwire.Ref, error) {
			if params.Ref == siblingRef {
				return canonicalB, nil
			}
			resolveMu.Lock()
			defer resolveMu.Unlock()
			return remapCanonical, nil
		},
		acquireRelay: func(ref appwire.Ref) (appsource.RelaySessionRoutePublicationLease, error) {
			if ref == canonicalA {
				return routeAwareTestLease(leaseA), nil
			}
			return routeAwareTestLease(leaseB), nil
		},
	}
	sources := appsource.NewRegistry()
	sources.Add(source)
	appServer := newHubAppServer(testWebConfig(t, hubcore.WebConfig{}), sources)
	hub := httptest.NewServer(http.HandlerFunc(appServer.ServeWebSocket))
	defer hub.Close()
	sibling := dialHubRPC(t, hub)
	defer sibling.Close()
	remap := dialHubRPC(t, hub)
	defer remap.Close()
	for _, client := range []*appwire.Client{sibling, remap} {
		mustInitializeHubClient(t, client)
	}
	if _, err := sibling.ThreadRead(context.Background(), appwire.ThreadReadParams{Ref: siblingRef, Subscribe: true}); err != nil {
		t.Fatalf("sibling ThreadRead: %v", err)
	}
	if _, err := remap.ThreadRead(context.Background(), appwire.ThreadReadParams{Ref: remapRef, Subscribe: true}); err != nil {
		t.Fatalf("remap initial ThreadRead: %v", err)
	}

	replacementReadEntered := make(chan struct{})
	releaseReplacementRead := make(chan struct{})
	var releaseOnce sync.Once
	releaseReplacement := func() { releaseOnce.Do(func() { close(releaseReplacementRead) }) }
	defer releaseReplacement()
	leaseB.mu.Lock()
	leaseB.readHook = func() {
		close(replacementReadEntered)
		<-releaseReplacementRead
	}
	leaseB.mu.Unlock()
	resolveMu.Lock()
	remapCanonical = canonicalB
	resolveMu.Unlock()
	replacementResult := make(chan error, 1)
	go func() {
		_, err := remap.ThreadRead(context.Background(), appwire.ThreadReadParams{
			Ref: remapRef, Subscribe: true, ReplaceSubscription: true,
		})
		replacementResult <- err
	}()
	<-replacementReadEntered

	deliver := func(delta string) {
		t.Helper()
		acknowledged := make(chan struct{})
		leaseB.deliveries <- appsource.RelayDelivery{
			Notification: appwire.Notification{
				Method: appwire.NotifyOverlayDelta,
				Params: testRawJSON(t, appwire.OverlayDeltaParams{
					Ref: collisionRef, ThreadID: "collision-authoritative", Delta: delta,
				}),
			},
			Acknowledge: func() { close(acknowledged) },
		}
		select {
		case <-sibling.Notifications():
		case got := <-remap.Notifications():
			t.Fatalf("colliding inherited route was stolen from sibling: %+v", got)
		case <-time.After(time.Second):
			t.Fatal("colliding authoritative route no longer reached its sibling owner")
		}
		<-acknowledged
	}
	deliver("during replacement read")
	releaseReplacement()
	if err := <-replacementResult; err != nil {
		t.Fatalf("replacement ThreadRead: %v", err)
	}
	deliver("after replacement cleanup")
}

func TestHubRelayRemapMovesDownstreamAndTargetRouteOwnership(t *testing.T) {
	previousInterval := hubRelayIdleInterval
	hubRelayIdleInterval = time.Millisecond
	t.Cleanup(func() { hubRelayIdleInterval = previousInterval })

	const (
		downstreamRef = "local:remap-downstream"
		oldTargetRef  = "local:authoritative-old"
		newTargetRef  = "local:authoritative-new"
	)
	canonicalOld := appwire.Ref{SourceID: "local", ThreadID: "canonical-old"}
	canonicalNew := appwire.Ref{SourceID: "local", ThreadID: "canonical-new"}
	newLease := func(targetRef string) *scriptedRelaySessionLease {
		return &scriptedRelaySessionLease{
			readFunc: func(appwire.ThreadReadParams) (appsource.RelayReadResult, error) {
				return appsource.RelayReadResult{
					Response: appwire.ThreadReadResponse{Thread: appwire.Thread{
						ID: "remap-downstream", Source: "local",
						Evener: appwire.EvenerThread{Ref: targetRef},
					}},
					Handoff: &guardedRelayHandoff{prepareAllowed: true, commitAllowed: true},
				}, nil
			},
			deliveries: make(chan appsource.RelayDelivery),
		}
	}
	oldLease := newLease(oldTargetRef)
	oldClosed := make(chan struct{})
	oldLease.closeHook = func() { close(oldClosed) }
	newLeaseValue := newLease(newTargetRef)
	var resolveMu sync.Mutex
	resolved := canonicalOld
	source := &relaySessionTestSource{
		resolveRelay: func(appwire.ThreadReadParams) (appwire.Ref, error) {
			resolveMu.Lock()
			defer resolveMu.Unlock()
			return resolved, nil
		},
		acquireRelay: func(ref appwire.Ref) (appsource.RelaySessionRoutePublicationLease, error) {
			if ref == canonicalOld {
				return routeAwareTestLease(oldLease), nil
			}
			return routeAwareTestLease(newLeaseValue), nil
		},
	}
	hub := newRelayTestServer(t, source)
	client := dialHubRPCInitialized(t, hub)
	if _, err := client.ThreadRead(context.Background(), appwire.ThreadReadParams{Ref: downstreamRef, Subscribe: true}); err != nil {
		t.Fatalf("old ThreadRead: %v", err)
	}
	resolveMu.Lock()
	resolved = canonicalNew
	resolveMu.Unlock()
	if _, err := client.ThreadRead(context.Background(), appwire.ThreadReadParams{
		Ref: downstreamRef, Subscribe: true, ReplaceSubscription: true,
	}); err != nil {
		t.Fatalf("replacement ThreadRead: %v", err)
	}

	staleAck := make(chan struct{})
	newLeaseValue.deliveries <- appsource.RelayDelivery{
		Notification: appwire.Notification{
			Method: appwire.NotifyOverlayDelta,
			Params: testRawJSON(t, appwire.OverlayDeltaParams{
				Ref: oldTargetRef, ThreadID: "authoritative-old", Delta: "stale",
			}),
		},
		Acknowledge: func() { close(staleAck) },
	}
	<-staleAck
	select {
	case got := <-client.Notifications():
		t.Fatalf("stale remap route delivered notification %+v", got)
	default:
	}

	liveAck := make(chan struct{})
	newLeaseValue.deliveries <- appsource.RelayDelivery{
		Notification: appwire.Notification{
			Method: appwire.NotifyOverlayDelta,
			Params: testRawJSON(t, appwire.OverlayDeltaParams{
				Ref: newTargetRef, ThreadID: "authoritative-new", Delta: "live",
			}),
		},
		Acknowledge: func() { close(liveAck) },
	}
	if got := <-client.Notifications(); got.Method != appwire.NotifyOverlayDelta {
		t.Fatalf("replacement route method = %q, want %q", got.Method, appwire.NotifyOverlayDelta)
	}
	<-liveAck
	select {
	case <-oldClosed:
	case <-time.After(time.Second):
		t.Fatal("remapped canonical handle did not retire after its stale command released")
	}
	if got := oldLease.closeCallCount(); got != 1 {
		t.Fatalf("old remapped lease closes = %d, want 1", got)
	}
	if got := newLeaseValue.closeCallCount(); got != 0 {
		t.Fatalf("replacement lease closes = %d, want 0", got)
	}
}

func TestHubAtomicRelayReadLetsDeletionWinAndAbortsHandoff(t *testing.T) {
	store, err := hubcore.NewDeletionStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const threadID = "02wMz5Txv1C3Hut0M8GCeB"
	ref := localAppRef(threadID)
	handoff := &recordingRelayHandoff{committed: make(chan struct{}), aborted: make(chan struct{})}
	resumeLocks := hubcore.NewResumeLocks()
	lease := &scriptedRelaySessionLease{
		readResult: appsource.RelayReadResult{
			Response: appwire.ThreadReadResponse{Thread: appwire.Thread{
				ID:        threadID,
				SessionID: threadID,
				Source:    "local",
				Evener:    appwire.EvenerThread{Ref: ref},
			}},
			Handoff: handoff,
		},
		deliveries: make(chan appsource.RelayDelivery),
		readHook: func() {
			targetLock := resumeLocks.For(threadID)
			if !targetLock.TryLock() {
				t.Fatal("atomic relay held deletion ownership across upstream read")
			}
			defer targetLock.Unlock()
			if _, err := store.Begin("project-atomic-read-0123456789", []hubcore.DeletionTarget{{
				Ref:      ref,
				ThreadID: threadID,
			}}); err != nil {
				t.Fatal(err)
			}
		},
	}
	source := &relaySessionTestSource{
		thread: lease.readResult.Response.Thread,
		lease:  lease,
	}
	relays := newHubRelay(
		appserver.NewServer(appserver.ServerConfig{ServerName: "relay-test", SourceID: "local"}),
		hubcore.WebConfig{DeletionStore: store, ResumeLocks: resumeLocks},
		appsource.NewRegistry(),
	)

	if _, err := relays.readThread(context.Background(), source, appwire.ThreadReadParams{
		Ref:       ref,
		Subscribe: true,
	}); !isTargetDeletedError(err) {
		t.Fatalf("atomic read error = %T %v, want targetDeleted", err, err)
	}
	// Abort also fires after the error response is enqueued - same bounded
	// wait as the commit checks, for the same scheduling-race reason.
	select {
	case <-handoff.aborted:
	case <-time.After(time.Second):
		t.Fatal("deletion-winning atomic read did not abort its live handoff")
	}
	select {
	case <-handoff.committed:
		t.Fatal("deletion-winning atomic read committed its handoff")
	default:
	}
}

func TestHubAtomicRejoinExcludesDeletionAtHandoffPrepareBoundary(t *testing.T) {
	store, err := hubcore.NewDeletionStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const threadID = "02wMz5Txv1C3Hut0M8GCeB"
	ref := localAppRef(threadID)
	resumeLocks := hubcore.NewResumeLocks()
	deletionCommitted := false
	var deletionErr error
	handoff := &guardedRelayHandoff{
		prepareAllowed: true,
		commitAllowed:  true,
		onPrepare: func() {
			targetLock := resumeLocks.For(threadID)
			if !targetLock.TryLock() {
				return
			}
			defer targetLock.Unlock()
			_, deletionErr = store.Begin("project-prepare-race-0123456789", []hubcore.DeletionTarget{{
				Ref:      ref,
				ThreadID: threadID,
			}})
			deletionCommitted = deletionErr == nil
		},
	}
	thread := appwire.Thread{
		ID:        threadID,
		SessionID: threadID,
		Source:    "local",
		Evener:    appwire.EvenerThread{Ref: ref},
	}
	source := &relaySessionTestSource{
		thread: thread,
		lease: &scriptedRelaySessionLease{
			readResult: appsource.RelayReadResult{
				Response: appwire.ThreadReadResponse{Thread: thread},
				Handoff:  handoff,
			},
			deliveries: make(chan appsource.RelayDelivery),
		},
	}
	sources := appsource.NewRegistry()
	sources.Add(source)
	appServer := newHubAppServer(testWebConfig(t, hubcore.WebConfig{
		DeletionStore: store,
		ResumeLocks:   resumeLocks,
	}), sources)
	hub := httptest.NewServer(http.HandlerFunc(appServer.ServeWebSocket))
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)

	_, readErr := client.ThreadRead(context.Background(), appwire.ThreadReadParams{
		Ref:       ref,
		Subscribe: true,
	})
	if deletionErr != nil {
		t.Fatalf("commit deletion at handoff Prepare: %v", deletionErr)
	}
	if deletionCommitted && readErr == nil {
		t.Fatal("thread/read succeeded after deletion committed between its post-read fence and handoff capture")
	}
	if !deletionCommitted && readErr != nil {
		t.Fatalf("thread/read lost deletion ownership at its final capture boundary: %v", readErr)
	}
}

func TestHubAtomicRelayPublicationStopsAfterDeletionWins(t *testing.T) {
	store, err := hubcore.NewDeletionStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const threadID = "02wMz5Txv1C3Hut0M8GCeB"
	ref := localAppRef(threadID)
	thread := appwire.Thread{
		ID:        threadID,
		SessionID: threadID,
		Source:    "local",
		Evener:    appwire.EvenerThread{Ref: ref},
	}
	deliveries := make(chan appsource.RelayDelivery, 1)
	source := &relaySessionTestSource{
		thread: thread,
		lease: &scriptedRelaySessionLease{
			readResult: appsource.RelayReadResult{
				Response: appwire.ThreadReadResponse{Thread: thread},
				Handoff:  &recordingRelayHandoff{committed: make(chan struct{}), aborted: make(chan struct{})},
			},
			deliveries: deliveries,
		},
	}
	sources := appsource.NewRegistry()
	sources.Add(source)
	appServer := newHubAppServer(testWebConfig(t, hubcore.WebConfig{
		DeletionStore: store,
		ResumeLocks:   hubcore.NewResumeLocks(),
	}), sources)
	hub := httptest.NewServer(http.HandlerFunc(appServer.ServeWebSocket))
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)
	if _, err := client.ThreadRead(context.Background(), appwire.ThreadReadParams{
		Ref:       ref,
		Subscribe: true,
	}); err != nil {
		t.Fatalf("ThreadRead: %v", err)
	}

	if _, err := store.Begin("project-atomic-publication-0123456789", []hubcore.DeletionTarget{{
		Ref:      ref,
		ThreadID: threadID,
	}}); err != nil {
		t.Fatal(err)
	}
	acknowledged := make(chan struct{})
	deliveries <- appsource.RelayDelivery{
		Notification: appwire.Notification{
			Method: appwire.NotifyOverlayDelta,
			Params: testRawJSON(t, appwire.OverlayDeltaParams{
				ThreadID: threadID,
				Ref:      ref,
				Delta:    "must not publish",
			}),
		},
		Acknowledge: func() { close(acknowledged) },
	}
	<-acknowledged
	select {
	case notification := <-client.Notifications():
		t.Fatalf("deleted target published notification %+v", notification)
	default:
	}
}

// TestHubRelayPublicationWaitsForHeldTargetAlias pins the Medium regression: the
// per-frame publication guard must not skip an acknowledged frame just because a
// deletion or a long-running Resume transiently holds the target alias. It waits
// (bounded) for the alias, then publishes. Held ownership delays the frame but
// does not drop it.
func TestHubRelayPublicationWaitsForHeldTargetAlias(t *testing.T) {
	store, err := hubcore.NewDeletionStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const threadID = "02wMz5Txv1C3Hut0M8GCeB"
	ref := localAppRef(threadID)
	thread := appwire.Thread{
		ID:        threadID,
		SessionID: threadID,
		Source:    "local",
		Evener:    appwire.EvenerThread{Ref: ref},
	}
	deliveries := make(chan appsource.RelayDelivery, 1)
	source := &relaySessionTestSource{
		thread: thread,
		lease: &scriptedRelaySessionLease{
			readResult: appsource.RelayReadResult{
				Response: appwire.ThreadReadResponse{Thread: thread},
				Handoff:  &recordingRelayHandoff{committed: make(chan struct{}), aborted: make(chan struct{})},
			},
			deliveries: deliveries,
		},
	}
	sources := appsource.NewRegistry()
	sources.Add(source)
	locks := hubcore.NewResumeLocks()
	appServer := newHubAppServer(testWebConfig(t, hubcore.WebConfig{
		DeletionStore: store,
		ResumeLocks:   locks,
	}), sources)
	hub := httptest.NewServer(http.HandlerFunc(appServer.ServeWebSocket))
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)
	if _, err := client.ThreadRead(context.Background(), appwire.ThreadReadParams{
		Ref:       ref,
		Subscribe: true,
	}); err != nil {
		t.Fatalf("ThreadRead: %v", err)
	}
	// Hold the alias exactly as a long-running Resume request does. The
	// subscription above must have released it first.
	held := locks.For(threadID)
	if !held.TryLock() {
		t.Fatal("relay subscription retains the target alias; fixture cannot isolate the publication guard")
	}
	release := sync.OnceFunc(held.Unlock)
	defer release()
	acknowledged := make(chan struct{})
	deliveries <- appsource.RelayDelivery{
		Notification: appwire.Notification{
			Method: appwire.NotifyOverlayDelta,
			Params: testRawJSON(t, appwire.OverlayDeltaParams{
				ThreadID: threadID,
				Ref:      ref,
				Delta:    "delayed not dropped",
			}),
		},
		Acknowledge: func() { close(acknowledged) },
	}
	// While the alias is held the frame must be neither acknowledged nor
	// broadcast: the guard is still waiting for the alias.
	select {
	case <-acknowledged:
		t.Fatal("held target alias acknowledged the frame before it could publish")
	case <-time.After(100 * time.Millisecond):
	}
	select {
	case notification := <-client.Notifications():
		t.Fatalf("held target alias published notification %+v", notification)
	default:
	}
	release()
	select {
	case <-acknowledged:
	case <-time.After(time.Second):
		t.Fatal("released target alias never published the acknowledged frame")
	}
	select {
	case notification := <-client.Notifications():
		if notification.Method != appwire.NotifyOverlayDelta {
			t.Fatalf("released target alias published %s, want %s", notification.Method, appwire.NotifyOverlayDelta)
		}
	case <-time.After(time.Second):
		t.Fatal("released target alias dropped the acknowledged frame")
	}
}

type relaySessionTestSource struct {
	relayLifecycleSource
	id    string
	lease *scriptedRelaySessionLease

	mu              sync.Mutex
	acquireCalls    int
	legacyReadCalls int
	legacySubCalls  int
	startTurnCalls  int
	resolveRelay    func(appwire.ThreadReadParams) (appwire.Ref, error)
	acquireRelay    func(appwire.Ref) (appsource.RelaySessionRoutePublicationLease, error)
}

type baseOnlyCanonicalRelaySource struct {
	relayLifecycleSource
	lease appsource.RelaySessionLease
}

func (*baseOnlyCanonicalRelaySource) ResolveRelaySession(params appwire.ThreadReadParams) (appwire.Ref, error) {
	return appwire.ParseRef(params.Ref)
}

func (s *baseOnlyCanonicalRelaySource) AcquireRelaySession(appwire.Ref) (appsource.RelaySessionLease, error) {
	return s.lease, nil
}

func TestHubRelayCanonicalSourceCannotAcquireBaseOnlyLease(t *testing.T) {
	source := any(&baseOnlyCanonicalRelaySource{lease: &scriptedRelaySessionLease{}})
	if _, valid := source.(appsource.RelaySessionSource); valid {
		t.Fatal("base-only RelaySessionLease still satisfies canonical RelaySessionSource acquisition")
	}
}

func (s *relaySessionTestSource) ID() string {
	if s.id != "" {
		return s.id
	}
	return "local"
}

func (s *relaySessionTestSource) ReadThread(context.Context, appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
	s.mu.Lock()
	s.legacyReadCalls++
	s.mu.Unlock()
	return appwire.ThreadReadResponse{}, errors.New("legacy ReadThread must not be used for an atomic LocalDaemon rejoin")
}

func (s *relaySessionTestSource) SubscribeThread(context.Context, appwire.ThreadReadParams) (<-chan appwire.Notification, error) {
	s.mu.Lock()
	s.legacySubCalls++
	s.mu.Unlock()
	return nil, errors.New("legacy SubscribeThread must not be used for a LocalDaemon relay")
}

func (s *relaySessionTestSource) StartTurn(context.Context, appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
	s.mu.Lock()
	s.startTurnCalls++
	s.mu.Unlock()
	return appwire.TurnStartResponse{Turn: appwire.Turn{ID: "turn-started"}}, nil
}

func (s *relaySessionTestSource) ResolveRelaySession(params appwire.ThreadReadParams) (appwire.Ref, error) {
	if s.resolveRelay != nil {
		return s.resolveRelay(params)
	}
	if params.Ref != "" {
		return appwire.ParseRef(params.Ref)
	}
	if params.ThreadID == "" {
		return appwire.Ref{}, errors.New("missing relay target")
	}
	return appwire.Ref{SourceID: s.ID(), ThreadID: params.ThreadID}, nil
}

func (s *relaySessionTestSource) AcquireRelaySession(ref appwire.Ref) (appsource.RelaySessionRoutePublicationLease, error) {
	s.mu.Lock()
	s.acquireCalls++
	s.mu.Unlock()
	if s.acquireRelay != nil {
		return s.acquireRelay(ref)
	}
	if s.lease == nil {
		return nil, nil
	}
	return routeAwareTestLease(s.lease), nil
}

func (s *relaySessionTestSource) acquireCallCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.acquireCalls
}

func (s *relaySessionTestSource) legacyReadCallCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.legacyReadCalls
}

func (s *relaySessionTestSource) legacySubscribeCallCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.legacySubCalls
}

func (s *relaySessionTestSource) startTurnCallCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.startTurnCalls
}

type scriptedRelaySessionLease struct {
	mu sync.Mutex

	readResult  appsource.RelayReadResult
	readErr     error
	readFunc    func(appwire.ThreadReadParams) (appsource.RelayReadResult, error)
	readHook    func()
	deliveries  chan appsource.RelayDelivery
	listenErr   error
	closeHook   func()
	readCalls   int
	listenCalls int
	closeCalls  int
}

func (l *scriptedRelaySessionLease) Read(_ context.Context, params appwire.ThreadReadParams) (appsource.RelayReadResult, error) {
	l.mu.Lock()
	l.readCalls++
	result, err, readFunc, hook := l.readResult, l.readErr, l.readFunc, l.readHook
	l.mu.Unlock()
	if hook != nil {
		hook()
	}
	if readFunc != nil {
		return readFunc(params)
	}
	return result, err
}

type routePublishingTestLease struct {
	appsource.RelaySessionLease
}

func routeAwareTestLease(lease appsource.RelaySessionLease) appsource.RelaySessionRoutePublicationLease {
	return &routePublishingTestLease{RelaySessionLease: lease}
}

func (l *routePublishingTestLease) ReadWithRoutePublication(
	ctx context.Context,
	params appwire.ThreadReadParams,
	routes *appsource.RelayRoutePublication,
) (appsource.RelayReadResult, error) {
	if routes != nil && routes.Begin != nil {
		routes.Begin()
	}
	result, err := l.Read(ctx, params)
	if err == nil && routes != nil && routes.Publish != nil {
		if err := routes.Publish(ctx, result.Response.Thread); err != nil {
			return appsource.RelayReadResult{}, err
		}
	}
	return result, err
}

func (l *scriptedRelaySessionLease) Listen(context.Context) (<-chan appsource.RelayDelivery, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.listenCalls++
	return l.deliveries, l.listenErr
}

func (l *scriptedRelaySessionLease) Close() {
	l.mu.Lock()
	l.closeCalls++
	hook := l.closeHook
	l.mu.Unlock()
	if hook != nil {
		hook()
	}
}

func (l *scriptedRelaySessionLease) readCallCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.readCalls
}

func (l *scriptedRelaySessionLease) listenCallCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.listenCalls
}

func (l *scriptedRelaySessionLease) closeCallCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.closeCalls
}

type recordingRelayHandoff struct {
	once      sync.Once
	committed chan struct{}
	aborted   chan struct{}
	onCommit  func()
	stale     bool
}

type guardedRelayHandoff struct {
	mu sync.Mutex

	prepareAllowed bool
	commitAllowed  bool
	onPrepare      func()
	prepared       bool
	prepareCalls   int
	commitCalls    int
	abortCalls     int
}

func (h *guardedRelayHandoff) Prepare() bool {
	h.mu.Lock()
	h.prepareCalls++
	hook := h.onPrepare
	allowed := h.prepareAllowed
	if allowed {
		h.prepared = true
	}
	h.mu.Unlock()
	if hook != nil {
		hook()
	}
	return allowed
}

func (h *guardedRelayHandoff) Commit() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.commitCalls++
	return h.prepared && h.commitAllowed
}

func (h *guardedRelayHandoff) Abort() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.abortCalls++
	return true
}

func (h *guardedRelayHandoff) isPrepared() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.prepared
}

func (h *guardedRelayHandoff) callCounts() (int, int, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.prepareCalls, h.commitCalls, h.abortCalls
}

func (h *recordingRelayHandoff) Prepare() bool {
	return !h.stale
}

func (h *recordingRelayHandoff) Commit() bool {
	won := false
	h.once.Do(func() {
		won = !h.stale
		close(h.committed)
		if h.onCommit != nil {
			h.onCommit()
		}
	})
	return won
}

func (h *recordingRelayHandoff) Abort() bool {
	won := false
	h.once.Do(func() {
		won = true
		close(h.aborted)
	})
	return won
}

// TestHubRelayPendingFrameWakesOnARoutePublishItRaced pins the wake-up a
// parked relay frame waits on. signalRouteChangeLocked closes the handle's
// route-change channel and installs a fresh one, so a listener that captures
// the channel after deciding to park -- rather than before reading the routes
// that decision rests on -- captures the replacement and sleeps through the
// publication it is waiting for. The park hook here holds the listener in
// exactly that gap while the replacement read publishes its routes.
func TestHubRelayPendingFrameWakesOnARoutePublishItRaced(t *testing.T) {
	const (
		downstreamRef       = "local:wake-downstream"
		oldAuthoritativeRef = "local:wake-authoritative-old"
		newAuthoritativeRef = "local:wake-authoritative-new"
	)
	canonicalOld := appwire.Ref{SourceID: "local", ThreadID: "wake-old"}
	canonicalNew := appwire.Ref{SourceID: "local", ThreadID: "wake-new"}
	newLease := func(authoritativeRef string) *scriptedRelaySessionLease {
		return &scriptedRelaySessionLease{
			readResult: appsource.RelayReadResult{
				Response: appwire.ThreadReadResponse{Thread: appwire.Thread{
					ID: "wake-downstream", Source: "local",
					Evener: appwire.EvenerThread{Ref: authoritativeRef},
				}},
				Handoff: &guardedRelayHandoff{prepareAllowed: true, commitAllowed: true},
			},
			deliveries: make(chan appsource.RelayDelivery),
		}
	}
	oldLease := newLease(oldAuthoritativeRef)
	replacementLease := newLease(newAuthoritativeRef)
	replacementReadEntered := make(chan struct{})
	releaseReplacementRead := make(chan struct{})
	replacementLease.readHook = func() {
		close(replacementReadEntered)
		<-releaseReplacementRead
	}
	var resolveMu sync.Mutex
	resolved := canonicalOld
	source := &relaySessionTestSource{
		resolveRelay: func(appwire.ThreadReadParams) (appwire.Ref, error) {
			resolveMu.Lock()
			defer resolveMu.Unlock()
			return resolved, nil
		},
		acquireRelay: func(ref appwire.Ref) (appsource.RelaySessionRoutePublicationLease, error) {
			if ref == canonicalOld {
				return routeAwareTestLease(oldLease), nil
			}
			return routeAwareTestLease(replacementLease), nil
		},
	}
	sources := appsource.NewRegistry()
	sources.Add(source)
	appServer := newHubAppServer(testWebConfig(t, hubcore.WebConfig{}), sources)
	hub := httptest.NewServer(http.HandlerFunc(appServer.ServeWebSocket))
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)
	if _, err := client.ThreadRead(context.Background(), appwire.ThreadReadParams{Ref: downstreamRef, Subscribe: true}); err != nil {
		t.Fatalf("initial ThreadRead: %v", err)
	}
	resolveMu.Lock()
	resolved = canonicalNew
	resolveMu.Unlock()

	// Hold the listener between parking the frame and waiting for its wake-up,
	// so the replacement read's route publication lands inside that gap.
	parked := make(chan struct{})
	resumeListener := make(chan struct{})
	var parkOnce sync.Once
	restoreWait := installObserveHubRelayWait(func() {
		parkOnce.Do(func() {
			close(parked)
			<-resumeListener
		})
	})
	t.Cleanup(restoreWait)

	replacementResult := make(chan error, 1)
	go func() {
		_, err := client.ThreadRead(context.Background(), appwire.ThreadReadParams{
			Ref: downstreamRef, Subscribe: true, ReplaceSubscription: true,
		})
		replacementResult <- err
	}()
	<-replacementReadEntered
	acknowledged := make(chan struct{})
	go func() {
		replacementLease.deliveries <- appsource.RelayDelivery{
			Notification: appwire.Notification{
				Method: appwire.NotifyOverlayDelta,
				Params: testRawJSON(t, appwire.OverlayDeltaParams{
					Ref: newAuthoritativeRef, ThreadID: "wake-authoritative-new",
					Delta: "raced publish",
				}),
			},
			Acknowledge: func() { close(acknowledged) },
		}
	}()
	select {
	case <-parked:
	case <-time.After(5 * time.Second):
		close(releaseReplacementRead)
		t.Fatal("changed-target notification was never parked for the pending replacement generation")
	}
	close(releaseReplacementRead)
	if err := <-replacementResult; err != nil {
		close(resumeListener)
		t.Fatalf("replacement ThreadRead: %v", err)
	}
	close(resumeListener)
	select {
	case got := <-client.Notifications():
		if got.Method != appwire.NotifyOverlayDelta {
			t.Fatalf("notification after raced publish method = %q, want %q", got.Method, appwire.NotifyOverlayDelta)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("parked notification slept through the route publication it raced")
	}
	<-acknowledged
}
