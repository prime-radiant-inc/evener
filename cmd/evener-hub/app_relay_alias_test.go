package hub

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appserver"
)

func TestHubRelaySharedSessionAliasesDeliverEachNotificationOnce(t *testing.T) {
	const (
		rootRef  = "local:root-thread"
		childRef = "local:child-thread"
	)
	pool := &aliasRelayPool{}
	source := &aliasRelaySource{
		pool: pool,
		canonicalRefs: map[string]appwire.Ref{
			"root-thread":  {SourceID: "local", ThreadID: "root-thread"},
			"child-thread": {SourceID: "local", ThreadID: "root-thread"},
		},
	}
	sources := appsource.NewRegistry()
	sources.Add(source)
	appServer := newHubAppServer(testWebConfig(t, hubcore.WebConfig{}), sources)
	hub := httptest.NewServer(http.HandlerFunc(appServer.ServeWebSocket))
	defer hub.Close()

	longLived := dialHubRPC(t, hub)
	defer longLived.Close()
	mustInitializeHubClient(t, longLived)
	for _, ref := range []string{rootRef, childRef} {
		if _, err := longLived.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: ref, Subscribe: true}); err != nil {
			t.Fatalf("subscribe long-lived client to %s: %v", ref, err)
		}
	}
	if got := source.acquireCallCount(); got != 1 {
		t.Fatalf("relay acquisitions = %d, want one canonical session", got)
	}
	if got := pool.listenerCount(); got != 1 {
		t.Fatalf("relay listeners = %d, want one canonical listener", got)
	}

	fresh := dialHubRPC(t, hub)
	defer fresh.Close()
	mustInitializeHubClient(t, fresh)
	if _, err := fresh.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: rootRef, Subscribe: true}); err != nil {
		t.Fatalf("subscribe fresh client: %v", err)
	}
	awaitLiveHubSubscriptions(t, appServer, 3)

	params, err := json.Marshal(appwire.OverlayDeltaParams{
		ThreadID: "root-thread",
		Ref:      rootRef,
		Delta:    "one logical delta",
	})
	if err != nil {
		t.Fatal(err)
	}
	pool.emit(t, appwire.Notification{Method: appwire.NotifyOverlayDelta, Params: params})
	// Every subscription is live, so each alias fanout has acknowledged and
	// enqueued the delta on its connection before emit returns. This
	// connection-wide marker is therefore an ordered drain barrier.
	appServer.BroadcastAll("test/alias-barrier", map[string]any{})

	if got := aliasDeltaCountUntilBarrier(t, longLived, "one logical delta"); got != 1 {
		t.Fatalf("long-lived root+child client received delta %d times, want once", got)
	}
	if got := aliasDeltaCountUntilBarrier(t, fresh, "one logical delta"); got != 1 {
		t.Fatalf("fresh root-only client received delta %d times, want once", got)
	}

	params, err = json.Marshal(appwire.OverlayDeltaParams{
		ThreadID: "child-thread",
		Ref:      childRef,
		Delta:    "one child delta",
	})
	if err != nil {
		t.Fatal(err)
	}
	pool.emit(t, appwire.Notification{Method: appwire.NotifyOverlayDelta, Params: params})
	appServer.BroadcastAll("test/alias-barrier", map[string]any{})
	if got := aliasDeltaCountUntilBarrier(t, longLived, "one child delta"); got != 1 {
		t.Fatalf("long-lived root+child client received child delta %d times, want once", got)
	}
	if got := aliasDeltaCountUntilBarrier(t, fresh, "one child delta"); got != 0 {
		t.Fatalf("fresh root-only client received child delta %d times, want none", got)
	}

	for _, tc := range []struct {
		name     string
		method   string
		params   string
		wantBoth int
		wantRoot int
	}{
		{
			name:     "untargeted fans out under every current key",
			method:   "test/alias-untargeted",
			params:   `{"value":"untargeted"}`,
			wantBoth: 2,
			wantRoot: 1,
		},
		{
			name:     "wrong-typed ref is malformed and fans out without thread fallback",
			method:   "test/alias-malformed",
			params:   `{"ref":1,"threadId":"child-thread"}`,
			wantBoth: 2,
			wantRoot: 1,
		},
		{
			name:     "unknown valid ref is dropped",
			method:   "test/alias-unknown",
			params:   `{"ref":"local:not-current"}`,
			wantBoth: 0,
			wantRoot: 0,
		},
		{
			name:     "foreign valid ref is dropped",
			method:   "test/alias-foreign",
			params:   `{"ref":"remote:root-thread"}`,
			wantBoth: 0,
			wantRoot: 0,
		},
		{
			name:     "empty string ref remains authoritative and is dropped",
			method:   "test/alias-empty-ref",
			params:   `{"ref":"","threadId":"child-thread"}`,
			wantBoth: 0,
			wantRoot: 0,
		},
		{
			name:     "empty string thread id remains targeted and is dropped",
			method:   "test/alias-empty-thread",
			params:   `{"threadId":""}`,
			wantBoth: 0,
			wantRoot: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool.emit(t, appwire.Notification{Method: tc.method, Params: json.RawMessage(tc.params)})
			appServer.BroadcastAll("test/alias-barrier", map[string]any{})
			if got := aliasMethodCountUntilBarrier(t, longLived, tc.method); got != tc.wantBoth {
				t.Fatalf("root+child client received %s %d times, want %d", tc.method, got, tc.wantBoth)
			}
			if got := aliasMethodCountUntilBarrier(t, fresh, tc.method); got != tc.wantRoot {
				t.Fatalf("root-only client received %s %d times, want %d", tc.method, got, tc.wantRoot)
			}
		})
	}
}

func TestHubRelayRealWireReadUnsubscribeAliases(t *testing.T) {
	pool := &aliasRelayPool{}
	source := &aliasRelaySource{canonicalRefs: map[string]appwire.Ref{
		"root-thread": {SourceID: "local", ThreadID: "root-thread"},
	}, pool: pool}
	sources := appsource.NewRegistry()
	sources.Add(source)
	appServer := newHubAppServer(testWebConfig(t, hubcore.WebConfig{}), sources)
	hub := httptest.NewServer(http.HandlerFunc(appServer.ServeWebSocket))
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)
	if _, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: "local:root-thread"}); err != nil {
		t.Fatalf("ref-only subscribe read: %v", err)
	}
	if _, err := client.ThreadUnsubscribe(t.Context(), appwire.ThreadUnsubscribeParams{ThreadID: "root-thread"}); err != nil {
		t.Fatalf("mixed-alias unsubscribe: %v", err)
	}
}

func TestHubRelaySharedSessionAliasesEnrichUntargetedOutputImages(t *testing.T) {
	const (
		rootRef  = "local:root-image"
		childRef = "local:child-image"
	)
	cwd := t.TempDir()
	png := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 0}
	if err := os.WriteFile(filepath.Join(cwd, "plot.png"), png, 0o644); err != nil {
		t.Fatal(err)
	}
	pool := &aliasRelayPool{}
	source := &aliasRelaySource{
		pool: pool,
		cwd:  cwd,
		canonicalRefs: map[string]appwire.Ref{
			"root-image":  {SourceID: "local", ThreadID: "root-image"},
			"child-image": {SourceID: "local", ThreadID: "root-image"},
		},
	}
	sources := appsource.NewRegistry()
	sources.Add(source)
	appServer := newHubAppServer(testWebConfig(t, hubcore.WebConfig{}), sources)
	hub := httptest.NewServer(http.HandlerFunc(appServer.ServeWebSocket))
	defer hub.Close()

	client := dialHubRPC(t, hub)
	defer client.Close()
	mustInitializeHubClient(t, client)
	for _, ref := range []string{rootRef, childRef} {
		if _, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: ref, Subscribe: true}); err != nil {
			t.Fatalf("subscribe client to %s: %v", ref, err)
		}
	}
	awaitLiveHubSubscriptions(t, appServer, 2)

	pool.emit(t, overlayToolNotification(map[string]any{}, appwire.ThreadItem{
		Type:          "commandExecution",
		ID:            "item-image",
		ToolName:      "write_file",
		CallID:        "call-image",
		ArgumentsJSON: `{"file_path":"plot.png"}`,
		Status:        appwire.TurnStatusInProgress,
	}))
	pool.emit(t, overlayToolNotification(map[string]any{}, appwire.ThreadItem{
		Type:     "commandExecution",
		ID:       "item-image",
		ToolName: "write_file",
		CallID:   "call-image",
		Output:   "wrote",
		Status:   appwire.TurnStatusCompleted,
	}))
	appServer.BroadcastAll("test/alias-barrier", map[string]any{})

	items := aliasCompletedItemsUntilBarrier(t, client, "item-image")
	if len(items) != 2 {
		t.Fatalf("completed item broadcasts = %d, want one enriched broadcast per alias", len(items))
	}
	for i, item := range items {
		if len(item.OutputImages) != 1 || item.OutputImages[0].Source != "written-file" || item.OutputImages[0].Path != "plot.png" {
			t.Fatalf("completed item %d OutputImages = %+v, want written-file plot.png descriptor", i, item.OutputImages)
		}
	}
}

func TestHubRelayRelayKeyImageMetadata(t *testing.T) {
	const (
		rootRef    = "local:image-root"
		childRef   = "local:image-child"
		missingRef = "local:image-missing"
	)
	rootDir := t.TempDir()
	childDir := t.TempDir()
	imageBytes := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 0}
	for path, contents := range map[string][]byte{
		filepath.Join(rootDir, "root.png"):                    imageBytes,
		filepath.Join(rootDir, "borrowed-only-from-root.png"): imageBytes,
		filepath.Join(childDir, "child.png"):                  imageBytes,
	} {
		if err := os.WriteFile(path, contents, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	pool := &aliasRelayPool{}
	source := &aliasRelaySource{
		pool: pool,
		canonicalRefs: map[string]appwire.Ref{
			"image-root":    {SourceID: "local", ThreadID: "image-root"},
			"image-child":   {SourceID: "local", ThreadID: "image-root"},
			"image-missing": {SourceID: "local", ThreadID: "image-root"},
		},
		threads: map[string]appwire.Thread{
			"image-root": {
				ID: "image-root", SessionID: "root-session", Source: "local", CWD: rootDir,
				Evener: appwire.EvenerThread{Ref: rootRef},
			},
			"image-child": {
				ID: "image-child", SessionID: "child-session", Source: "local", CWD: childDir,
				Evener: appwire.EvenerThread{Ref: childRef},
			},
			"image-missing": {
				ID: "image-missing", Source: "local",
				Evener: appwire.EvenerThread{Ref: missingRef},
			},
		},
	}
	sources := appsource.NewRegistry()
	sources.Add(source)
	appServer := newHubAppServer(testWebConfig(t, hubcore.WebConfig{
		StateDir: t.TempDir(),
	}), sources)
	hub := httptest.NewServer(http.HandlerFunc(appServer.ServeWebSocket))
	defer hub.Close()
	client := dialHubRPC(t, hub)
	defer client.Close()
	mustInitializeHubClient(t, client)
	for _, ref := range []string{rootRef, childRef, missingRef} {
		if _, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: ref, Subscribe: true}); err != nil {
			t.Fatalf("subscribe client to %s: %v", ref, err)
		}
	}
	awaitLiveHubSubscriptions(t, appServer, 3)

	tests := []struct {
		name       string
		ref        string
		threadID   string
		itemID     string
		callID     string
		path       string
		wantImages []appwire.OutputImage
	}{
		{name: "root uses root metadata", ref: rootRef, threadID: "image-root", itemID: "root-item", callID: "root-call", path: "root.png", wantImages: []appwire.OutputImage{{Source: "written-file", Path: "root.png"}}},
		{name: "child uses child metadata", ref: childRef, threadID: "image-child", itemID: "child-item", callID: "child-call", path: "child.png", wantImages: []appwire.OutputImage{{Source: "written-file", Path: "child.png"}}},
		{name: "missing metadata does not borrow root", ref: missingRef, threadID: "image-missing", itemID: "missing-item", callID: "missing-call", path: "borrowed-only-from-root.png"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pool.emit(t, overlayToolNotification(map[string]any{"ref": tc.ref, "threadId": tc.threadID}, appwire.ThreadItem{
				Type: "commandExecution", ID: tc.itemID, ToolName: "write_file", CallID: tc.callID,
				ArgumentsJSON: `{"file_path":"` + tc.path + `"}`, Status: appwire.TurnStatusInProgress,
			}))
			pool.emit(t, overlayToolNotification(map[string]any{"ref": tc.ref, "threadId": tc.threadID}, appwire.ThreadItem{
				Type: "commandExecution", ID: tc.itemID, ToolName: "write_file", CallID: tc.callID,
				Output: "wrote", Status: appwire.TurnStatusCompleted,
			}))
			appServer.BroadcastAll("test/alias-barrier", map[string]any{})
			items := aliasCompletedItemsUntilBarrier(t, client, tc.itemID)
			if len(items) != 1 {
				t.Fatalf("completed item broadcasts = %d, want exactly one", len(items))
			}
			got := items[0].OutputImages
			if len(got) != len(tc.wantImages) {
				t.Fatalf("OutputImages = %+v, want %+v", got, tc.wantImages)
			}
			for i := range got {
				if got[i].Source != tc.wantImages[i].Source || got[i].Path != tc.wantImages[i].Path {
					t.Fatalf("OutputImages = %+v, want %+v", got, tc.wantImages)
				}
			}
		})
	}
}

func TestHubRelayConcurrentAliasesShareCanonicalHandle(t *testing.T) {
	const (
		rootRef  = "local:root-concurrent"
		childRef = "local:child-concurrent"
	)
	acquireEntered := make(chan struct{}, 2)
	releaseAcquire := make(chan struct{})
	childResolved := make(chan struct{})
	var childResolveOnce sync.Once
	pool := &aliasRelayPool{}
	source := &aliasRelaySource{
		pool: pool,
		canonicalRefs: map[string]appwire.Ref{
			"root-concurrent":  {SourceID: "local", ThreadID: "root-concurrent"},
			"child-concurrent": {SourceID: "local", ThreadID: "root-concurrent"},
		},
		resolveHook: func(params appwire.ThreadReadParams) {
			if params.Ref == childRef {
				childResolveOnce.Do(func() { close(childResolved) })
			}
		},
		acquireEntered: acquireEntered,
		acquireGate:    releaseAcquire,
	}
	relays := newHubRelay(
		appserver.NewServer(appserver.ServerConfig{ServerName: "relay-test", SourceID: "local"}),
		hubcore.WebConfig{},
		appsource.NewRegistry(),
	)

	type readResult struct {
		read *hubThreadReadResult
		err  error
	}
	read := func(ref string) <-chan readResult {
		result := make(chan readResult, 1)
		go func() {
			got, err := relays.readThread(context.Background(), source, appwire.ThreadReadParams{Ref: ref, Subscribe: true})
			result <- readResult{read: got, err: err}
		}()
		return result
	}

	rootResult := read(rootRef)
	<-acquireEntered
	childResult := read(childRef)
	<-childResolved
	close(releaseAcquire)

	for ref, result := range map[string]<-chan readResult{rootRef: rootResult, childRef: childResult} {
		got := <-result
		if got.err != nil {
			t.Fatalf("readThread(%s): %v", ref, got.err)
		}
		got.read.finish(false)
	}
	if got := source.acquireCallCount(); got != 1 {
		t.Fatalf("relay acquisitions = %d, want one for concurrent aliases", got)
	}
	if got := pool.listenerCount(); got != 1 {
		t.Fatalf("relay listeners = %d, want one for concurrent aliases", got)
	}
}

func TestHubRelayThreadIDReadUsesAuthoritativeResponseRef(t *testing.T) {
	pool := &aliasRelayPool{}
	source := &aliasRelaySource{
		pool:              pool,
		authoritativeRefs: map[string]string{"lookup-thread": "local:workspace-thread"},
	}
	sources := appsource.NewRegistry()
	sources.Add(source)
	appServer := newHubAppServer(testWebConfig(t, hubcore.WebConfig{}), sources)
	hub := httptest.NewServer(http.HandlerFunc(appServer.ServeWebSocket))
	defer hub.Close()

	client := dialHubRPC(t, hub)
	defer client.Close()
	mustInitializeHubClient(t, client)
	if _, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{ThreadID: "lookup-thread", Subscribe: true}); err != nil {
		t.Fatalf("subscribe by thread id: %v", err)
	}
	awaitLiveHubSubscriptions(t, appServer, 1)
	params, err := json.Marshal(appwire.OverlayDeltaParams{
		ThreadID: "lookup-thread",
		Ref:      "local:workspace-thread",
		Delta:    "authoritative workspace delta",
	})
	if err != nil {
		t.Fatal(err)
	}
	pool.emit(t, appwire.Notification{Method: appwire.NotifyOverlayDelta, Params: params})
	appServer.BroadcastAll("test/alias-barrier", map[string]any{})
	if got := aliasDeltaCountUntilBarrier(t, client, "authoritative workspace delta"); got != 1 {
		t.Fatalf("thread-id subscriber received authoritative-ref delta %d times, want once", got)
	}
}

func TestRelayNotificationRoutingKey(t *testing.T) {
	tests := []struct {
		name        string
		params      string
		wantKey     string
		wantRouting relayNotificationRouting
	}{
		{name: "string ref wins over thread id", params: `{"ref":"local:root","threadId":"child"}`, wantKey: "local:root", wantRouting: relayNotificationTargeted},
		{name: "empty string ref wins without fallback", params: `{"ref":"","threadId":"child"}`, wantKey: "", wantRouting: relayNotificationTargeted},
		{name: "wrong-typed ref is malformed without fallback", params: `{"ref":1,"threadId":"child"}`, wantRouting: relayNotificationMalformed},
		{name: "string thread id falls back through source", params: `{"threadId":"child"}`, wantKey: "local:child", wantRouting: relayNotificationTargeted},
		{name: "empty string thread id remains targeted", params: `{"threadId":""}`, wantKey: "local:", wantRouting: relayNotificationTargeted},
		{name: "missing routing fields are untargeted", params: `{}`, wantRouting: relayNotificationUntargeted},
		{name: "invalid json is malformed", params: `{`, wantRouting: relayNotificationMalformed},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotKey, gotRouting := relayNotificationRoutingKey(appwire.Notification{Params: json.RawMessage(tc.params)}, "local")
			if gotKey != tc.wantKey || gotRouting != tc.wantRouting {
				t.Fatalf("relayNotificationRoutingKey() = (%q, %v), want (%q, %v)", gotKey, gotRouting, tc.wantKey, tc.wantRouting)
			}
		})
	}
}

type aliasRelaySource struct {
	relayLifecycleSource
	pool              *aliasRelayPool
	cwd               string
	threads           map[string]appwire.Thread
	authoritativeRefs map[string]string
	canonicalRefs     map[string]appwire.Ref

	mu             sync.Mutex
	acquireCalls   int
	resolveHook    func(appwire.ThreadReadParams)
	acquireGate    <-chan struct{}
	acquireEntered chan<- struct{}
}

func (*aliasRelaySource) ID() string { return "local" }

func (s *aliasRelaySource) ResolveRelaySession(params appwire.ThreadReadParams) (appwire.Ref, error) {
	if s.resolveHook != nil {
		s.resolveHook(params)
	}
	var ref appwire.Ref
	if params.Ref != "" {
		parsed, err := appwire.ParseRef(params.Ref)
		if err != nil {
			return appwire.Ref{}, err
		}
		ref = parsed
	} else {
		if params.ThreadID == "" {
			return appwire.Ref{}, errors.New("missing relay target")
		}
		ref = appwire.Ref{SourceID: s.ID(), ThreadID: params.ThreadID}
	}
	if canonical := s.canonicalRefs[ref.ThreadID]; canonical != (appwire.Ref{}) {
		return canonical, nil
	}
	return ref, nil
}

func (s *aliasRelaySource) AcquireRelaySession(appwire.Ref) (appsource.RelaySessionRoutePublicationLease, error) {
	s.mu.Lock()
	s.acquireCalls++
	s.mu.Unlock()
	if s.acquireEntered != nil {
		s.acquireEntered <- struct{}{}
	}
	if s.acquireGate != nil {
		<-s.acquireGate
	}
	return &aliasRelayLease{source: s}, nil
}

func (s *aliasRelaySource) acquireCallCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.acquireCalls
}

type aliasRelayLease struct {
	source *aliasRelaySource
}

func (l *aliasRelayLease) Read(_ context.Context, params appwire.ThreadReadParams) (appsource.RelayReadResult, error) {
	threadID := params.ThreadID
	authoritativeRef := params.Ref
	if params.Ref != "" {
		ref, err := appwire.ParseRef(params.Ref)
		if err != nil {
			return appsource.RelayReadResult{}, err
		}
		threadID = ref.ThreadID
	}
	if mapped := l.source.authoritativeRefs[threadID]; mapped != "" {
		authoritativeRef = mapped
	}
	if authoritativeRef == "" {
		authoritativeRef = appwire.Ref{SourceID: "local", ThreadID: threadID}.String()
	}
	thread := appwire.Thread{
		ID:        threadID,
		SessionID: threadID,
		Source:    "local",
		CWD:       l.source.cwd,
		Evener:    appwire.EvenerThread{Ref: authoritativeRef},
	}
	if configured, ok := l.source.threads[threadID]; ok {
		thread = configured
	}
	return appsource.RelayReadResult{
		Response: appwire.ThreadReadResponse{Thread: thread, TargetSessionToolsSupported: new(true)},
		Handoff:  &recordingRelayHandoff{committed: make(chan struct{}), aborted: make(chan struct{})},
	}, nil
}

func (l *aliasRelayLease) ReadWithRoutePublication(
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

func (l *aliasRelayLease) Listen(context.Context) (<-chan appsource.RelayDelivery, error) {
	return l.source.pool.listen(), nil
}

func (*aliasRelayLease) Close() {}

type aliasRelayPool struct {
	mu        sync.Mutex
	listeners []chan appsource.RelayDelivery
}

func (p *aliasRelayPool) listen() <-chan appsource.RelayDelivery {
	p.mu.Lock()
	defer p.mu.Unlock()
	listener := make(chan appsource.RelayDelivery)
	p.listeners = append(p.listeners, listener)
	return listener
}

func (p *aliasRelayPool) listenerCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.listeners)
}

func (p *aliasRelayPool) emit(t *testing.T, notification appwire.Notification) {
	t.Helper()
	p.mu.Lock()
	listeners := append([]chan appsource.RelayDelivery(nil), p.listeners...)
	p.mu.Unlock()
	for _, listener := range listeners {
		ack := make(chan struct{})
		var once sync.Once
		delivery := appsource.RelayDelivery{
			Notification: notification,
			Acknowledge:  func() { once.Do(func() { close(ack) }) },
		}
		select {
		case listener <- delivery:
		case <-time.After(2 * time.Second):
			t.Fatal("relay listener did not accept notification")
		}
		select {
		case <-ack:
		case <-time.After(2 * time.Second):
			t.Fatal("relay listener did not acknowledge notification")
		}
	}
}

// awaitLiveHubSubscriptions blocks until the hub holds at least want live
// thread subscriptions and none is still buffering.
//
// A thread/read response enters the connection's send queue before appserver
// commits the hydration capture that response opened -- enqueueResponse hands
// the message to the writer goroutine and only then calls the finalizer. So a
// client's ThreadRead can return while its own subscription is still
// buffering, and Subscriptions.Route parks a relay broadcast in that buffer
// instead of delivering it. A BroadcastAll barrier enqueued next goes straight
// to the connection, ahead of the buffered frame, and a test counting frames
// up to the barrier sees none.
func awaitLiveHubSubscriptions(t *testing.T, server *appserver.Server, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		var live, buffering int
		for _, row := range server.DebugSubscriptions().Subscriptions {
			switch {
			case row.Withdrawn:
			case row.Buffering:
				buffering++
			default:
				live++
			}
		}
		if buffering == 0 && live >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("hub subscriptions never settled: %d live, %d buffering, want %d live", live, buffering, want)
		}
		time.Sleep(time.Millisecond)
	}
}

func aliasDeltaCountUntilBarrier(t *testing.T, client *appwire.Client, delta string) int {
	t.Helper()
	count := 0
	for _, notification := range notificationsUntilBarrier(t, client) {
		if notification.Method == appwire.NotifyOverlayDelta {
			var params appwire.OverlayDeltaParams
			if json.Unmarshal(notification.Params, &params) == nil && params.Delta == delta {
				count++
			}
		}
	}
	return count
}

func aliasMethodCountUntilBarrier(t *testing.T, client *appwire.Client, method string) int {
	t.Helper()
	count := 0
	for _, notification := range notificationsUntilBarrier(t, client) {
		if notification.Method == method {
			count++
		}
	}
	return count
}

func aliasCompletedItemsUntilBarrier(t *testing.T, client *appwire.Client, itemID string) []appwire.ThreadItem {
	t.Helper()
	var items []appwire.ThreadItem
	for _, notification := range notificationsUntilBarrier(t, client) {
		if notification.Method == appwire.NotifyOverlayUpserted {
			var params appwire.OverlayUpsertedParams
			if json.Unmarshal(notification.Params, &params) == nil && params.Item.Item.ID == itemID && params.Item.Item.Status == appwire.TurnStatusCompleted {
				items = append(items, params.Item.Item)
			}
		}
	}
	return items
}

// overlayToolNotification is the overlay/upserted a daemon publishes for a
// tool call's running state, with fields (a ref, a thread id) naming its
// target.
func overlayToolNotification(fields map[string]any, item appwire.ThreadItem) appwire.Notification {
	fields["item"] = appwire.OverlayItem{Key: "tool:" + item.CallID, Kind: appwire.OverlayTool, CallID: item.CallID, Item: item}
	return *appwire.NotificationMessage(appwire.NotifyOverlayUpserted, fields).Notification
}
