package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
	daemonserver "primeradiant.com/evener/server"
)

// Only the external provider is scripted. Both reads cross the actual runtime
// binding and the hub's existing discovery/read owners.
type managerReadAdapter struct {
	requests []llm.Request
	ref      string
	step     int
	watch    bool
}
type managerNamedAdapter struct {
	*managerReadAdapter
	name string
}

func (a *managerNamedAdapter) Name() string { return a.name }
func (*managerReadAdapter) Name() string    { return "openai" }
func (*managerReadAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}
func (a *managerReadAdapter) Complete(_ context.Context, r llm.Request) (llm.Response, error) {
	if len(r.Tools) == 0 {
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "Manager read test"}}}}, nil
	}
	raw, _ := json.Marshal(r)
	var captured llm.Request
	_ = json.Unmarshal(raw, &captured)
	a.requests = append(a.requests, captured)
	a.step++
	if a.watch && a.step == 1 {
		return activityRelayTool("job_watch", map[string]any{"operation": "create", "hub": map[string]any{"ref": a.ref, "events": []string{"status"}, "completion": true}, "intent": "Watch this session's recorded completion"}), nil
	}
	if a.watch {
		return activityRelayTool("communicate", map[string]any{"content": "watch registered", "next": "send_and_end_turn"}), nil
	}
	switch a.step {
	case 1:
		return activityRelayTool("job_list", map[string]any{"hub": map[string]any{"mode": "discovery"}}), nil
	case 2:
		return activityRelayTool("job_status", map[string]any{"hub": map[string]any{"ref": a.ref}}), nil
	default:
		return activityRelayTool("communicate", map[string]any{"content": "read complete", "next": "send_and_end_turn"}), nil
	}
}

type snapshotBoundarySource struct {
	*appsource.LocalDaemonSource
	afterRead func()
}

func (s *snapshotBoundarySource) AcquireRelaySession(ref appwire.Ref) (appsource.RelaySessionRoutePublicationLease, error) {
	lease, err := s.LocalDaemonSource.AcquireRelaySession(ref)
	if err != nil {
		return nil, err
	}
	return &snapshotBoundaryLease{RelaySessionRoutePublicationLease: lease, afterRead: s.afterRead}, nil
}

type snapshotBoundaryLease struct {
	appsource.RelaySessionRoutePublicationLease
	afterRead func()
}

func (l *snapshotBoundaryLease) ReadWithRoutePublication(ctx context.Context, params appwire.ThreadReadParams, routes *appsource.RelayRoutePublication) (appsource.RelayReadResult, error) {
	read, err := l.RelaySessionRoutePublicationLease.ReadWithRoutePublication(ctx, params, routes)
	if err == nil {
		l.afterRead()
	}
	return read, err
}

func TestSessionToolsWatchSnapshotHandoff(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	const ref = "local:manager-workspace"
	const instance = "manager-instance"
	stack := newObservationDaemonStack(t, observationDaemonStackConfig{
		daemonConfig: daemonserver.ServerConfig{HubToken: "test-token"},
		ref:          ref,
		instance:     instance,
		wrapSource: func(daemon *daemonserver.Server, source *appsource.LocalDaemonSource) appsource.Source {
			// Change state only after the real upstream snapshot is captured, before
			// its canonical handoff commits or the Manager watch starts listening.
			return &snapshotBoundarySource{LocalDaemonSource: source, afterRead: func() {
				daemon.SetProcessingTurn("turn-at-snapshot-boundary")
			}}
		},
	})
	daemon, source, sources, cfg := stack.daemon, stack.source, stack.sources, stack.cfg
	server := appserver.NewServer(appserver.ServerConfig{})
	defer server.Shutdown(ctx)
	relays := newHubRelay(server, cfg, sources)
	owner := &sessionOperations{cfg: cfg, sources: sources, relays: relays, server: server}
	appserver.HandleTyped(server.Router(), appwire.MethodThreadRead, owner.Read)
	binding := &boundSessionOperations{owner: owner, local: source, binding: appwire.SessionBinding{Ref: ref, InstanceID: instance, HubID: "hub-test", BindingID: "binding"}}
	parsed, err := appwire.ParseRef(ref)
	if err != nil {
		t.Fatal(err)
	}
	observer, err := source.AcquireRelaySession(parsed)
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Close()
	notifications, err := observer.Listen(ctx)
	if err != nil {
		t.Fatal(err)
	}
	observed := make(chan struct{}, 1)
	go func() {
		for delivery := range notifications {
			delivery.Acknowledge()
			if delivery.Notification.Method == appwire.NotifyThreadStatusChanged {
				select {
				case observed <- struct{}{}:
				default:
				}
			}
		}
	}()
	updates, err := binding.Watch(ctx, appwire.SessionWatchRequest{Ref: ref, Events: []string{"status"}})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case update := <-updates:
		if update.Snapshot == nil {
			t.Fatalf("missing initial snapshot: %+v", update)
		}
		if update.Snapshot.Thread.Status.Type == appwire.ThreadStatusActive {
			t.Fatal("initial snapshot already contains the boundary transition")
		}
	case <-ctx.Done():
		t.Fatal("missing initial snapshot")
	}
	select {
	case <-observed:
	case <-ctx.Done():
		t.Fatal("concurrent observer lost transition")
	}
	select {
	case update := <-updates:
		if update.Notification == nil || update.Notification.Method != appwire.NotifyThreadStatusChanged {
			t.Fatalf("missing boundary status: %+v", update)
		}
		var status appwire.ThreadStatusChangedParams
		if err := json.Unmarshal(update.Notification.Params, &status); err != nil || status.Status.Type != appwire.ThreadStatusActive || status.Ref != ref {
			t.Fatalf("boundary status=%+v err=%v", status, err)
		}
	case <-ctx.Done():
		t.Fatal("snapshot-to-listener transition lost without a second transition")
	}
	if n := daemon.AppServer().SubscriberCount(ref); n != 1 {
		t.Fatalf("upstream subscriptions=%d, want one canonical subscription", n)
	}
}

func TestSessionToolsAutomaticBindingLifecycleAndReconnect(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	const ref = "local:manager-workspace"
	const instance = "manager-instance"
	type connection struct {
		ctx     context.Context
		client  appwire.SessionHubClient
		binding appwire.SessionBinding
	}
	bound := make(chan connection, 8)
	daemon := daemonserver.NewServer(daemonserver.ServerConfig{HubToken: "test-token"})
	defer daemon.Close()
	identity, err := daemonserver.PrepareAppIdentityForRef("local", instance, ref, "")
	if err != nil {
		t.Fatal(err)
	}
	daemon.ReplaceAppIdentity(identity, nil)
	daemon.AppServer().InstallSessionTools(func(life context.Context, binding appwire.SessionBinding, client appwire.SessionHubClient) error {
		bound <- connection{life, client, binding}
		return nil
	})
	sockets := make(chan net.Conn, 8)
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(daemon.AppServer().ServeWebSocket))
	upstream.Config.ConnState = func(c net.Conn, state http.ConnState) {
		if state == http.StateHijacked {
			// This callback runs under the httptest server's connection-state
			// mutex, so a blocking send here wedges the whole server — every
			// later state transition, including the cleanup Close. Thread
			// re-reads arrive on fresh connections, so more sockets can be
			// captured than the channel holds before the drain below takes
			// one; the capture must never block the server.
			go func() { sockets <- c }()
		}
	}
	upstream.Start()
	defer upstream.Close()
	entry := rendezvous.Entry{Protocol: appwire.ProtocolVersion, Endpoint: upstream.URL, SourceID: "local", ThreadID: instance, SessionID: instance, WorkspaceRef: ref, InstanceID: instance, HubToken: "test-token"}
	// The roster entry carries the session's own start-time Manager property;
	// there is no hub-side enable to cycle.
	source := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
		return []appsource.LocalDaemonEntry{{Entry: entry, SessionID: instance, Manager: true}}
	}, upstream.Client())
	sources := appsource.NewRegistry()
	sources.Add(source)
	cfg := testWebConfig(t, hubcore.WebConfig{HubID: "hub-test", Roster: hubcore.NewRosterWithEntries(hubcore.LiveEntry{Entry: entry, SessionID: instance, Status: "active", Manager: true})})
	web := NewWebServer(cfg)
	hubServer := newHubAppServerWithNavigation(cfg, sources, web.navigation, web.resolveTopLevelSessionRef)
	hubHTTP := httptest.NewServer(http.HandlerFunc(hubServer.ServeWebSocket))
	defer hubHTTP.Close()
	human := dialHubRPC(t, hubHTTP)
	defer human.Close()
	if _, err := human.Initialize(ctx, appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}); err != nil {
		t.Fatal(err)
	}
	life, stop := context.WithCancel(ctx)
	defer stop()
	var workers sync.WaitGroup
	startSessionTools(life, sources, func(f func()) { workers.Go(f) })
	next := func() connection {
		t.Helper()
		select {
		case c := <-bound:
			return c
		case <-ctx.Done():
			t.Fatal("automatic binding did not arrive")
			return connection{}
		}
	}
	first := next()
	if first.binding.Ref != ref || first.binding.InstanceID != instance {
		t.Fatalf("discovered binding=%+v", first.binding)
	}
	request := appwire.SessionOperationRequest{Discover: &appwire.ThreadListParams{}}
	response, err := first.client.Invoke(ctx, request)
	if err != nil || response.Discover == nil {
		t.Fatalf("manager discovery=%+v err=%v", response, err)
	}
	for _, watch := range []appwire.SessionWatchRequest{{Ref: ref, Events: []string{"unknown"}}} {
		if _, err := first.client.Watch(ctx, watch); err == nil {
			t.Fatalf("unsupported observation accepted: %+v", watch)
		}
	}
	watchCtx, cancelWatch := context.WithCancel(ctx)
	updates, err := first.client.Watch(watchCtx, appwire.SessionWatchRequest{Ref: ref, Events: []string{"status"}})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case update := <-updates:
		if update.Snapshot == nil || update.Metadata.Ref != ref {
			t.Fatalf("initial observation=%+v", update)
		}
	case <-ctx.Done():
		t.Fatal("no initial observation")
	}
	if n := daemon.AppServer().SubscriberCount(ref); n == 0 {
		t.Fatal("status watch has no upstream subscription")
	}
	daemon.SetProcessingTurn("turn-status")
	select {
	case update := <-updates:
		if update.Notification == nil || update.Notification.Method != appwire.NotifyThreadStatusChanged {
			t.Fatalf("live observation=%+v", update)
		}
	case <-ctx.Done():
		t.Fatal("no live status observation")
	}
	cancelWatch()
	select {
	case _, ok := <-updates:
		if ok {
			t.Fatal("cancelled consumer remained open")
		}
	case <-ctx.Done():
		t.Fatal("cancelled observation did not close")
	}
	updates, err = first.client.Watch(ctx, appwire.SessionWatchRequest{Ref: ref, Events: []string{"status"}})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-updates:
	case <-ctx.Done():
		t.Fatal("no second initial observation")
	}
	// Break the physical websocket without changing discovery identity.
	select {
	case socket := <-sockets:
		_ = socket.Close()
	case <-ctx.Done():
		t.Fatal("no physical websocket")
	}
	select {
	case _, ok := <-updates:
		if ok {
			t.Fatal("disconnected consumer remained open")
		}
	case <-ctx.Done():
		t.Fatal("disconnected observation did not close")
	}
	second := next()
	if second.binding.BindingID == first.binding.BindingID {
		t.Fatal("reconnect reused binding ID")
	}
	if _, err = first.client.State(ctx); err == nil {
		t.Fatal("disconnected binding remains usable")
	}
	if _, err = second.client.State(ctx); err != nil {
		t.Fatalf("reconnected state: %v", err)
	}
	stop()
	drained := make(chan struct{})
	go func() { workers.Wait(); close(drained) }()
	select {
	case <-drained:
	case <-ctx.Done():
		t.Fatal("session-tools shutdown did not drain")
	}
	select {
	case <-second.ctx.Done():
	case <-ctx.Done():
		t.Fatal("shutdown left binding alive")
	}
	// A new hub process reconstructs its sources and binds the same Manager.
	restarted := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
		return []appsource.LocalDaemonEntry{{Entry: entry, SessionID: instance, Manager: true}}
	}, upstream.Client())
	restartedSources := appsource.NewRegistry()
	restartedSources.Add(restarted)
	_ = newHubAppServerWithNavigation(cfg, restartedSources, web.navigation, web.resolveTopLevelSessionRef)
	restartLife, restartStop := context.WithCancel(ctx)
	defer restartStop()
	var restartWorkers sync.WaitGroup
	startSessionTools(restartLife, restartedSources, func(f func()) { restartWorkers.Go(f) })
	third := next()
	restored, err := third.client.State(ctx)
	if err != nil || !restored.Manager || restored.Ref != ref {
		t.Fatalf("hub restart state=%+v err=%v", restored, err)
	}
	if _, err := third.client.Invoke(ctx, request); err != nil {
		t.Fatalf("restarted binding lost manager discovery: %v", err)
	}
	restartStop()
	restartWorkers.Wait()
}

func TestManagerAdmissionRealToolRead(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	adapter := &managerReadAdapter{}
	client := llm.NewClient()
	client.Register(adapter)
	client.Register(&managerNamedAdapter{managerReadAdapter: adapter, name: "anthropic"})
	stateDir, workDir := t.TempDir(), t.TempDir()
	session, err := agent.NewSession(client, provider.NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(workDir), agent.SessionConfig{StateDir: stateDir, Sandbox: "off", Manager: true, ResolveProfile: func(ref string) (*provider.Profile, error) { return provider.Resolve(provider.EmbeddedRegistry(), ref) }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(session.Close)
	ref := "local:" + session.ID()
	adapter.ref = ref
	daemon := daemonserver.NewServer(daemonserver.ServerConfig{HubToken: "test-token"})
	t.Cleanup(daemon.Close)
	identity, err := daemonserver.PrepareAppIdentityForRef("local", session.ID(), ref, session.TranscriptPath())
	if err != nil {
		t.Fatal(err)
	}
	daemon.ReplaceAppIdentity(identity.WithBootGeneration("7@manager"), nil)
	daemon.UpdateSessionInfo(session.ID(), "", "")
	daemon.SetState("idle")
	daemon.SetWorkingDir(workDir)
	daemon.SetSessionTools(func() *agent.Session { return session })
	daemon.WireTranscriptHistory(session)
	sockets := make(chan net.Conn, 8)
	reconnectReady := make(chan struct{})
	var releaseOnce sync.Once
	releaseReconnect := func() { releaseOnce.Do(func() { close(reconnectReady) }) }
	defer releaseReconnect()
	var connections atomic.Int32
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if connections.Add(1) > 1 {
			select {
			case <-reconnectReady:
			case <-r.Context().Done():
				return
			}
		}
		daemon.AppServer().ServeWebSocket(w, r)
	}))
	upstream.Config.ConnState = func(c net.Conn, state http.ConnState) {
		if state == http.StateHijacked {
			// This callback runs under the httptest server's connection-state
			// mutex, so a blocking send here wedges the whole server — every
			// later state transition, including the cleanup Close. Thread
			// re-reads arrive on fresh connections, so more sockets can be
			// captured than the channel holds before the drain below takes
			// one; the capture must never block the server.
			go func() { sockets <- c }()
		}
	}
	upstream.Start()
	t.Cleanup(upstream.Close)
	entry := rendezvous.Entry{Protocol: appwire.ProtocolVersion, Endpoint: upstream.URL, SourceID: "local", ThreadID: session.ID(), SessionID: session.ID(), WorkspaceRef: ref, InstanceID: session.ID(), HubToken: "test-token", WorkingDir: workDir, StateDir: stateDir}
	source := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
		return []appsource.LocalDaemonEntry{{Entry: entry, SessionID: session.ID(), Manager: true}}
	}, upstream.Client())
	sources := appsource.NewRegistry()
	sources.Add(source)
	cfg := testWebConfig(t, hubcore.WebConfig{HubID: "hub-test", Roster: hubcore.NewRosterWithEntries(hubcore.LiveEntry{Entry: entry, SessionID: session.ID(), Status: "active", Manager: true})})
	web := NewWebServer(cfg)
	_ = newHubAppServerWithNavigation(cfg, sources, web.navigation, web.resolveTopLevelSessionRef)
	// Establish the real canonical relay, not a test implementation of the hub interface.
	parsed, _ := appwire.ParseRef(ref)
	lease, err := source.AcquireRelaySession(parsed)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	read, err := lease.Read(ctx, appwire.ThreadReadParams{Ref: ref, Subscribe: true})
	if err != nil {
		t.Fatal(err)
	}
	if !read.Handoff.Commit() {
		t.Fatal("initial relay snapshot was not committed")
	}
	adapter.step = 0
	adapter.requests = nil
	if _, err = session.ProcessInput(ctx, "discover sessions and read this session", nil); err != nil {
		t.Fatal(err)
	}
	if len(adapter.requests) != 3 {
		t.Fatalf("provider requests=%d, want two tool calls plus final", len(adapter.requests))
	}
	assertManagerRequestSurface(t, adapter.requests[0], true)
	var results []appwire.SessionOperationResponse
	var contents []any
	for _, message := range adapter.requests[2].Messages {
		for _, part := range message.Content {
			if part.ToolResult != nil {
				contents = append(contents, part.ToolResult)
				var response appwire.SessionOperationResponse
				raw, _ := json.Marshal(part.ToolResult.Content)
				if text, ok := part.ToolResult.Content.(string); ok {
					raw = []byte(text)
				}
				if json.Unmarshal(raw, &response) == nil && response.Actor.Kind == "manager" {
					results = append(results, response)
				}
			}
		}
	}
	if len(results) != 2 {
		raw, _ := json.Marshal(contents)
		t.Fatalf("expected actual Manager discovery and status results, got %d: %s", len(results), raw)
	}
	if results[0].Discover == nil || len(results[0].Discover.Sources) != 1 || results[0].Discover.Sources[0].ID != "local" {
		t.Fatalf("discovery=%+v", results[0])
	}
	foundRef := false
	for _, thread := range results[0].Discover.Threads.Data {
		if thread.Evener.Ref == ref && thread.Evener.InstanceID == session.ID() {
			foundRef = true
		}
	}
	if !foundRef {
		t.Fatalf("discovery did not return source-qualified live ref: %+v", results[0].Discover.Threads)
	}
	if results[1].Read == nil || results[1].Read.Thread.Evener.Ref != ref || results[1].Read.Thread.Evener.InstanceID != session.ID() {
		t.Fatalf("status=%+v", results[1])
	}
	if len(results[1].FollowUps) != 1 || results[1].FollowUps[0].Tool != "job_status" || results[1].FollowUps[0].Arguments.Hub.Ref != ref {
		t.Fatalf("status follow-up=%+v", results[1].FollowUps)
	}
	for _, model := range []string{"gpt-5", "anthropic/claude-opus-4-6"} {
		if err = session.SetModel("", model); err != nil {
			t.Fatal(err)
		}
		if _, err = session.ProcessInput(ctx, "capture switched request", nil); err != nil {
			t.Fatal(err)
		}
		assertManagerRequestSurface(t, adapter.requests[len(adapter.requests)-1], true)
	}
	// Hold only the next transport handshake while capturing the disconnected
	// request, then let the existing relay reconnect normally.
	select {
	case socket := <-sockets:
		_ = socket.Close()
	case <-ctx.Done():
		t.Fatal("no runtime socket")
	}
	// The hub learns of the closed socket on its own read loop. A read it sends
	// before then goes to the dead connection and fails as a retryable loss, so
	// the disconnected part starts once the hub has dropped the connection.
	testwait.Until(t, "the hub to drop the closed daemon connection", func() bool {
		_, known := source.SessionToolsSupported(parsed)
		return !known
	})
	if _, err = session.ProcessInput(ctx, "capture disconnected request", nil); err != nil {
		t.Fatal(err)
	}
	// The start-time property keeps the Manager surface even while the hub
	// transport is down; only the operations fail.
	assertManagerRequestSurface(t, adapter.requests[len(adapter.requests)-1], true)
	releaseReconnect()
	reconnected, err := lease.Read(ctx, appwire.ThreadReadParams{Ref: ref, Subscribe: true})
	if err != nil {
		t.Fatal(err)
	}
	if !reconnected.Handoff.Commit() {
		t.Fatal("reconnect snapshot not committed")
	}
	if _, err = session.ProcessInput(ctx, "capture reconnected request", nil); err != nil {
		t.Fatal(err)
	}
	assertManagerRequestSurface(t, adapter.requests[len(adapter.requests)-1], true)
	adapter.watch, adapter.step = true, 0
	adapter.requests = nil
	if _, err = session.ProcessInput(ctx, "install Manager watch over real connection", nil); err != nil {
		t.Fatal(err)
	}
	if len(adapter.requests) < 2 {
		t.Fatalf("watch provider requests=%d, want tool call and result", len(adapter.requests))
	}
	registered := false
	for _, request := range adapter.requests[1:] {
		for _, message := range request.Messages {
			for _, part := range message.Content {
				if part.ToolResult != nil && part.ToolResult.Name == "job_watch" {
					var payload map[string]any
					if json.Unmarshal(part.ToolResult.ToolState, &payload) == nil {
						id, _ := payload["watch_id"].(string)
						watching, _ := payload["watching"].(bool)
						registered = registered || !part.ToolResult.IsError && id != "" && watching
					}
				}
			}
		}
	}
	if !registered {
		var results []any
		for _, request := range adapter.requests[1:] {
			for _, message := range request.Messages {
				for _, part := range message.Content {
					if part.ToolResult != nil && part.ToolResult.Name == "job_watch" {
						results = append(results, part.ToolResult)
					}
				}
			}
		}
		encoded, _ := json.Marshal(results)
		t.Fatalf("scripted runtime job_watch has no successful registration: %s", encoded)
	}
}

func TestSessionToolsRuntimeIdentityReplacement(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	workDir := t.TempDir()
	newRuntime := func(ref string) (*agent.Session, *managerReadAdapter) {
		t.Helper()
		adapter := &managerReadAdapter{}
		client := llm.NewClient()
		client.Register(adapter)
		session, err := agent.NewSession(client, provider.NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(workDir), agent.SessionConfig{StateDir: t.TempDir(), Sandbox: "off", Manager: true})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(session.Close)
		adapter.ref = ref
		return session, adapter
	}
	first, firstAdapter := newRuntime("")
	ref := "local:" + first.ID()
	firstAdapter.ref = ref
	var current atomic.Pointer[agent.Session]
	current.Store(first)
	daemon := daemonserver.NewServer(daemonserver.ServerConfig{HubToken: "test-token"})
	defer daemon.Close()
	daemon.SetSessionTools(current.Load)
	setIdentity := func(session *agent.Session) {
		t.Helper()
		identity, err := daemonserver.PrepareAppIdentityForRef("local", session.ID(), ref, session.TranscriptPath())
		if err != nil {
			t.Fatal(err)
		}
		daemon.ReplaceAppIdentity(identity, nil)
		daemon.UpdateSessionInfo(session.ID(), "", "")
		daemon.SetState("idle")
		daemon.SetWorkingDir(workDir)
		daemon.WireTranscriptHistory(session)
	}
	setIdentity(first)
	sockets := make(chan struct{}, 4)
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(daemon.AppServer().ServeWebSocket))
	upstream.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateHijacked {
			sockets <- struct{}{}
		}
	}
	upstream.Start()
	defer upstream.Close()
	var entry atomic.Pointer[rendezvous.Entry]
	setEntry := func(session *agent.Session) {
		entry.Store(&rendezvous.Entry{Protocol: appwire.ProtocolVersion, Endpoint: upstream.URL, SourceID: "local", ThreadID: session.ID(), SessionID: session.ID(), WorkspaceRef: ref, InstanceID: session.ID(), HubToken: "test-token", WorkingDir: workDir})
	}
	setEntry(first)
	source := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
		e := *entry.Load()
		return []appsource.LocalDaemonEntry{{Entry: e, SessionID: e.SessionID, Manager: true}}
	}, upstream.Client())
	sources := appsource.NewRegistry()
	sources.Add(source)
	cfg := testWebConfig(t, hubcore.WebConfig{HubID: "hub-test"})
	web := NewWebServer(cfg)
	_ = newHubAppServerWithNavigation(cfg, sources, web.navigation, web.resolveTopLevelSessionRef)
	life, stop := context.WithCancel(ctx)
	var workers sync.WaitGroup
	defer func() { stop(); workers.Wait() }()
	startSessionTools(life, sources, func(f func()) { workers.Go(f) })
	parsed, _ := appwire.ParseRef(ref)
	lease, err := source.AcquireRelaySession(parsed)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	read := func() {
		t.Helper()
		snapshot, err := lease.Read(ctx, appwire.ThreadReadParams{Ref: ref})
		if err != nil {
			t.Fatal(err)
		}
		if !snapshot.Handoff.Commit() {
			t.Fatal("snapshot commit failed")
		}
	}
	read()
	select {
	case <-sockets:
	case <-ctx.Done():
		t.Fatal("initial transport missing")
	}
	if _, err := first.ProcessInput(ctx, "read through original binding", nil); err != nil {
		t.Fatal(err)
	}
	assertManagerRequestSurface(t, firstAdapter.requests[0], true)
	replacement, replacementAdapter := newRuntime(ref)
	if replacement.ID() == first.ID() {
		t.Fatal("runtime identity was not replaced")
	}
	current.Store(replacement)
	setIdentity(replacement)
	setEntry(replacement)
	// The old runtime keeps its Manager surface: the start-time property never
	// leaves a session. Its binding is superseded below, and the supersede tests
	// cover the admission failure on a dead binding against real sockets.
	if _, err := first.ProcessInput(ctx, "capture obsolete binding", nil); err != nil {
		t.Fatal(err)
	}
	assertManagerRequestSurface(t, firstAdapter.requests[len(firstAdapter.requests)-1], true)
	source.ReconcileSessionTools()
	select {
	case <-sockets:
	case <-ctx.Done():
		t.Fatal("replacement did not reconnect")
	}
	// The canonical owner reconnects with the replacement identity. A read is
	// the handshake completion barrier, not a substituted Manager client.
	read()
	if _, err := replacement.ProcessInput(ctx, "discover and read replacement", nil); err != nil {
		t.Fatal(err)
	}
	assertManagerRequestSurface(t, replacementAdapter.requests[0], true)
	var useful bool
	for _, message := range replacementAdapter.requests[len(replacementAdapter.requests)-1].Messages {
		for _, part := range message.Content {
			if part.ToolResult == nil {
				continue
			}
			text, ok := part.ToolResult.Content.(string)
			if !ok {
				continue
			}
			var response appwire.SessionOperationResponse
			if json.Unmarshal([]byte(text), &response) == nil && response.Read != nil && response.Read.Thread.Evener.InstanceID == replacement.ID() {
				useful = true
			}
		}
	}
	if !useful {
		t.Fatal("replacement did not complete a useful Manager status read")
	}
}

func assertManagerRequestSurface(t *testing.T, request llm.Request, enabled bool) {
	t.Helper()
	found := 0
	control := 0
	for _, definition := range request.Tools {
		if definition.Name == "session_control" {
			control++
			if !enabled {
				t.Fatal("session_control exposed while Manager is disabled")
			}
			properties, ok := definition.Parameters["properties"].(map[string]any)
			if !ok {
				t.Fatal("session_control has no typed properties")
			}
			action, ok := properties["action"].(map[string]any)
			if !ok {
				t.Fatalf("session_control action schema = %#v", properties["action"])
			}
			values, ok := action["enum"].([]any)
			if !ok || len(values) != 20 || values[0] != "approval" || values[19] != "seen" {
				t.Fatalf("session_control actions = %#v, want all 20 human controls", action)
			}
			continue
		}
		if definition.Name != "job_list" && definition.Name != "job_status" {
			continue
		}
		found++
		_, hasHub := definition.Parameters["properties"].(map[string]any)["hub"]
		if hasHub != enabled {
			t.Fatalf("%s hub=%v want %v", definition.Name, hasHub, enabled)
		}
	}
	if found != 2 {
		t.Fatalf("implemented job tools=%d, want 2", found)
	}
	if enabled && control != 1 {
		t.Fatalf("Manager request has %d session_control tools, want one", control)
	}
}

// Each case crosses the real human RPC owner and the Manager's typed owner in
// separate stores. A rejected request may not alter either store.
func TestManagerHumanControlsParity(t *testing.T) {
	cases := []struct {
		name, method string
		request      appwire.SessionControlRequest
		effect       func(*testing.T, *WebServer) any
		accepted     bool
	}{
		{"approval", appwire.MethodEvenerSandboxEscalationResolve, appwire.SessionControlRequest{Action: "approval", Approval: &appwire.SandboxEscalationResolveParams{Ref: "local:missing", EscalationID: "missing", Approve: true}}, nil, false},
		{"resume", appwire.MethodThreadResume, appwire.SessionControlRequest{Action: "resume", Resume: &appwire.ThreadResumeParams{Ref: "local:missing"}}, nil, false},
		{"fork", appwire.MethodThreadFork, appwire.SessionControlRequest{Action: "fork", Fork: &appwire.ThreadForkParams{Ref: "local:02wMz5Txv1C3Hut0M8GCeB", Aside: true}}, func(t *testing.T, w *WebServer) any {
			t.Helper()
			matches, err := filepath.Glob(filepath.Join(w.cfg.StateDir, "projects", "project-control-0123456789", "sessions", "*.meta.json"))
			if err != nil {
				t.Fatal(err)
			}
			for _, match := range matches {
				id := filepath.Base(match)
				id = id[:len(id)-len(".meta.json")]
				if id == "02wMz5Txv1C3Hut0M8GCeB" {
					continue
				}
				meta, err := schema.LoadSessionMeta(filepath.Dir(filepath.Dir(match)), id)
				if err != nil || meta.ParentSessionID != "02wMz5Txv1C3Hut0M8GCeB" {
					t.Fatalf("fork child meta=%+v err=%v", meta, err)
				}
			}
			return len(matches)
		}, true},
		{"clear", appwire.MethodThreadClear, appwire.SessionControlRequest{Action: "clear", Clear: &appwire.ThreadClearParams{Ref: "local:missing", ClientMutationID: "clear-1", ExpectedInstanceID: "missing"}}, nil, false},
		{"model", appwire.MethodThreadModelSet, appwire.SessionControlRequest{Action: "model", Model: &appwire.ThreadModelSetParams{Ref: "local:missing", Model: "test"}}, nil, false},
		{"vision_model", appwire.MethodThreadVisionModelSet, appwire.SessionControlRequest{Action: "vision_model", VisionModel: &appwire.ThreadVisionModelSetParams{Ref: "local:missing", VisionModel: "test"}}, nil, false},
		{"reasoning_effort", appwire.MethodThreadReasoningEffortSet, appwire.SessionControlRequest{Action: "reasoning_effort", ReasoningEffort: &appwire.ThreadReasoningEffortSetParams{Ref: "local:missing"}}, nil, false},
		{"compact", appwire.MethodThreadCompactStart, appwire.SessionControlRequest{Action: "compact", Compact: &appwire.ThreadCompactStartParams{Ref: "local:missing"}}, nil, false},
		{"drain_queue", appwire.MethodTurnDrainAsSteer, appwire.SessionControlRequest{Action: "drain_queue", DrainQueue: &appwire.TurnDrainAsSteerParams{Ref: "local:missing", ClientMutationID: "drain-1", ExpectedInstanceID: "missing"}}, nil, false},
		{"promote_queued", appwire.MethodTurnPromoteQueuedAsSteer, appwire.SessionControlRequest{Action: "promote_queued", PromoteQueued: &appwire.TurnPromoteQueuedAsSteerParams{Ref: "local:missing", ClientMutationID: "promote-1", ExpectedInstanceID: "missing", ExpectedEntryID: "stale"}}, nil, false},
		{"cancel_queued", appwire.MethodTurnCancelQueued, appwire.SessionControlRequest{Action: "cancel_queued", CancelQueued: &appwire.TurnCancelQueuedParams{Ref: "local:missing", ClientMutationID: "cancel-1", ExpectedInstanceID: "missing", ExpectedEntryID: "stale"}}, nil, false},
		{"rename", appwire.MethodEvenerThreadNameSet, appwire.SessionControlRequest{Action: "rename", Rename: &appwire.ThreadNameSetParams{Ref: "local:" + projectDeleteCanonicalSessionIDs[0], Name: "Changed"}}, func(t *testing.T, w *WebServer) any {
			t.Helper()
			entry, ok := w.cfg.Past.Find(projectDeleteCanonicalSessionIDs[0])
			if !ok {
				t.Fatal("rename target missing")
			}
			meta, err := schema.LoadSessionMeta(entry.StateDir, entry.Row().ID)
			if err != nil {
				t.Fatal(err)
			}
			return meta.Name
		}, true},
		{"goal", appwire.MethodGoalSet, appwire.SessionControlRequest{Action: "goal", Goal: &appwire.GoalSetParams{Ref: "local:missing", Objective: "Changed"}}, nil, false},
		{"human_notes", appwire.MethodNotesHumanSet, appwire.SessionControlRequest{Action: "human_notes", HumanNotes: &appwire.NotesHumanSetParams{Ref: "local:missing", ClientMutationID: "notes-1", ExpectedInstanceID: "missing", Note: "Changed"}}, nil, false},
		{"remove_url", appwire.MethodUrlsRemove, appwire.SessionControlRequest{Action: "remove_url", RemoveURL: &appwire.UrlsRemoveParams{Ref: "local:missing", ClientMutationID: "url-1", ExpectedInstanceID: "missing", ID: "missing"}}, nil, false},
		{"archive", appwire.MethodEvenerArchiveSet, appwire.SessionControlRequest{Action: "archive", Archive: &appwire.ArchiveParams{Kind: appwire.ArchiveTargetSession, ID: "local:session-a", Archived: true}}, func(t *testing.T, w *WebServer) any {
			t.Helper()
			d, e := w.cfg.Archive.Decisions()
			if e != nil {
				t.Fatal(e)
			}
			return d[hubcore.ArchiveKey{Kind: "session", ID: "session-a"}]
		}, true},
		{"delete", appwire.MethodEvenerSessionDelete, appwire.SessionControlRequest{Action: "delete", Delete: &appwire.SessionDeleteParams{Ref: "local:" + projectDeleteCanonicalSessionIDs[0]}}, func(t *testing.T, w *WebServer) any {
			t.Helper()
			_, present := w.cfg.Past.Find(projectDeleteCanonicalSessionIDs[0])
			return present
		}, true},
		{"pin", appwire.MethodEvenerSessionPinAssign, appwire.SessionControlRequest{Action: "pin", Pin: &appwire.SessionPinAssignParams{SessionRef: "local:session-a", SectionName: new("Research")}}, func(t *testing.T, w *WebServer) any {
			t.Helper()
			a, e := w.cfg.PinSections.Assignments()
			if e != nil {
				t.Fatal(e)
			}
			return len(a)
		}, true},
		{"unpin", appwire.MethodEvenerSessionPinUnpin, appwire.SessionControlRequest{Action: "unpin", Unpin: &appwire.SessionPinUnpinParams{SessionRef: "local:session-a"}}, func(t *testing.T, w *WebServer) any {
			t.Helper()
			a, e := w.cfg.PinSections.Assignments()
			if e != nil {
				t.Fatal(e)
			}
			return len(a)
		}, true},
		{"seen", appwire.MethodEvenerSessionSeenSet, appwire.SessionControlRequest{Action: "seen", Seen: &appwire.SessionSeenSetParams{Sessions: []appwire.SessionSeenMark{{Ref: "local:session-a", SeenThrough: time.Now().Add(-time.Minute).UnixMilli()}}}}, func(t *testing.T, w *WebServer) any {
			t.Helper()
			s, e := w.cfg.SessionSeen.Snapshot()
			if e != nil {
				t.Fatal(e)
			}
			return len(s.Records)
		}, true},
	}
	tested := map[string]bool{}
	for _, tc := range cases {
		tested[tc.name] = true
	}
	for field := range reflect.TypeFor[appwire.SessionControlRequest]().Fields() {
		action, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if action != "action" && !tested[action] {
			t.Errorf("control action %q has no case", action)
		}
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fixture := func() *WebServer {
				if tc.name == "delete" || tc.name == "rename" || tc.name == "fork" {
					root := t.TempDir()
					workDir := filepath.Join(root, "project")
					if err := os.MkdirAll(workDir, 0o755); err != nil {
						t.Fatal(err)
					}
					stateDir := filepath.Join(root, "projects", "project-control-0123456789")
					if tc.name == "fork" {
						buildRPCParentSessionWithWorkingDir(t, stateDir, workDir)
					} else {
						writeSession(t, stateDir, projectDeleteCanonicalSessionIDs[0], workDir)
					}
					past := closeOnCleanup(t, hubcore.NewPastIndex(filepath.Join(root, "projects", "*")))
					if _, err := past.Rebuild(); err != nil {
						t.Fatal(err)
					}
					return NewWebServer(hubcore.WebConfig{StateDir: root, Past: past, Roster: hubcore.NewRosterWithEntries(), Archive: closeOnCleanup(t, hubcore.NewArchiveStore(filepath.Join(root, "archive.db"))), PinSections: closeOnCleanup(t, hubcore.NewPinSectionStore(filepath.Join(root, "pins.db"))), SessionSeen: closeOnCleanup(t, hubcore.NewSessionSeenStore(filepath.Join(root, "seen.db")))})
				}
				w := NewWebServer(testWebConfig(t, hubcore.WebConfig{Archive: closeOnCleanup(t, hubcore.NewArchiveStore(t.TempDir()+"/archive.db")), PinSections: closeOnCleanup(t, hubcore.NewPinSectionStore(t.TempDir()+"/pins.db")), SessionSeen: closeOnCleanup(t, hubcore.NewSessionSeenStore(t.TempDir()+"/seen.db"))}))
				w.injectMetasForTest([]schema.SessionMeta{topLevelMeta("session-a")})
				return w
			}
			human, manager := fixture(), fixture()
			if tc.name == "unpin" {
				for _, w := range []*WebServer{human, manager} {
					_, _, e := w.cfg.PinSections.CreateOrReuseAndAssign("Research", "", "session-a", time.Now())
					if e != nil {
						t.Fatal(e)
					}
				}
			}
			var beforeHuman, beforeManager any
			beforeHumanStores, beforeManagerStores := controlStoresSnapshot(t, human), controlStoresSnapshot(t, manager)
			if tc.effect != nil {
				beforeHuman, beforeManager = tc.effect(t, human), tc.effect(t, manager)
			}
			// Each payload sits under its action's name in the encoded request.
			encoded, e := json.Marshal(tc.request)
			if e != nil {
				t.Fatal(e)
			}
			var payloads map[string]json.RawMessage
			if e := json.Unmarshal(encoded, &payloads); e != nil {
				t.Fatal(e)
			}
			_, humanErr := human.appRPC.Router().Dispatch(t.Context(), appwire.Request{ID: appwire.NewIntID(1), Method: tc.method, Params: payloads[tc.name]})
			owner := &sessionOperations{cfg: manager.cfg, sources: manager.sources, navigation: manager.navigation, resolve: manager.resolveTopLevelSessionRef, server: manager.appRPC}
			requireProjectRefusal(t, owner, appwire.SessionOperationRequest{Control: &tc.request})
			if after := controlStoresSnapshot(t, manager); !reflect.DeepEqual(beforeManagerStores, after) {
				t.Fatal("unconfirmed project changed a control store")
			}
			_, managerErr := owner.Control(t.Context(), tc.request)
			if (humanErr == nil) != tc.accepted || (managerErr == nil) != tc.accepted {
				t.Fatalf("human=%v manager=%v accepted=%v", humanErr, managerErr, tc.accepted)
			}
			if !tc.accepted {
				humanWire, managerWire := appserver.WireError(humanErr), appserver.WireError(managerErr)
				if humanWire.Code != managerWire.Code || humanWire.Message != managerWire.Message {
					t.Fatalf("human refusal=%v manager refusal=%v", humanWire, managerWire)
				}
				if after := controlStoresSnapshot(t, human); !reflect.DeepEqual(beforeHumanStores, after) {
					t.Fatalf("human refused %s but state changed: before=%v after=%v", tc.name, beforeHumanStores, after)
				}
				if after := controlStoresSnapshot(t, manager); !reflect.DeepEqual(beforeManagerStores, after) {
					t.Fatalf("Manager refused %s but state changed: before=%v after=%v", tc.name, beforeManagerStores, after)
				}
			}
			if tc.effect != nil {
				h, m := tc.effect(t, human), tc.effect(t, manager)
				if !reflect.DeepEqual(h, m) {
					t.Fatalf("effects diverged: human=%v manager=%v", h, m)
				}
				if tc.accepted && reflect.DeepEqual(h, beforeHuman) || !tc.accepted && (!reflect.DeepEqual(h, beforeHuman) || !reflect.DeepEqual(m, beforeManager)) {
					t.Fatalf("accepted mutation unchanged or rejected mutation changed: before=%v after=%v", beforeHuman, h)
				}
			}
		})
	}
}
func controlStoresSnapshot(t *testing.T, w *WebServer) any {
	t.Helper()
	archive, err := w.cfg.Archive.Decisions()
	if err != nil {
		t.Fatal(err)
	}
	pins, err := w.cfg.PinSections.Assignments()
	if err != nil {
		t.Fatal(err)
	}
	seen, err := w.cfg.SessionSeen.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	return struct{ Archive, Pins, Seen any }{archive, pins, seen.Records}
}

func requireProjectRefusal(t *testing.T, owner *sessionOperations, request appwire.SessionOperationRequest) {
	t.Helper()
	caller := appwire.ManagerView{Manager: true, ProjectManager: true, Ref: "local:manager", InstanceID: "manager-instance"}
	ctx := context.WithValue(t.Context(), sessionBindingContextKey{}, appwire.SessionBinding{Ref: caller.Ref, InstanceID: caller.InstanceID, HubID: "hub-test", BindingID: "authenticated-binding"})
	if _, err := owner.Invoke(ctx, caller, request); err == nil || appserver.WireError(err).Code != appwire.CodeInvalidRequest {
		t.Fatalf("project admission did not refuse before dispatch: %v", err)
	}
}

func TestProjectManagerChecksEveryOperationTarget(t *testing.T) {
	owner, _, _, caller := managerReadFixture(t)
	managerProjectFixture(t, owner)
	const foreign = "other:shared"
	marks := []appwire.SessionSeenMark{{Ref: "local:shared", SeenThrough: 1}, {Ref: caller.Ref, SeenThrough: 1}}
	for name, request := range map[string]appwire.SessionOperationRequest{
		"read":                  {Read: &appwire.ThreadReadParams{Ref: foreign}},
		"continuation":          {Turns: &appwire.ThreadTurnsListParams{Ref: foreign, Cursor: "opaque"}},
		"fetch":                 {Fetch: &appwire.SessionFetchRequest{Ref: foreign, FetchCursor: "opaque"}},
		"tasks":                 {Tasks: &appwire.SessionTasksRequest{Ref: foreign}},
		"activity":              {Activity: &appwire.SessionActivityRequest{Ref: foreign, Resource: appwire.SessionActivityResourceSummary}},
		"job":                   {Job: &appwire.JobsGetParams{Ref: foreign, JobID: "job_a"}},
		"output":                {JobOutput: &appwire.JobsOutputParams{Ref: foreign, JobID: "job_a"}},
		"create":                {Create: &appwire.ThreadStartParams{CWD: t.TempDir()}},
		"start":                 {Start: &appwire.TurnStartParams{Ref: foreign}},
		"queue":                 {Queue: &appwire.TurnQueueParams{Ref: foreign}},
		"steer":                 {Steer: &appwire.TurnSteerParams{Ref: foreign}},
		"conflicting resume":    {Control: &appwire.SessionControlRequest{Action: "resume", Resume: &appwire.ThreadResumeParams{Ref: "local:shared", Session: "manager"}}},
		"conflicting interrupt": {Stop: &appwire.SessionStopRequest{Mode: "interrupt", Interrupt: &appwire.TurnInterruptParams{Ref: "local:shared", ThreadID: "manager"}}},
		"mixed batch":           {Control: &appwire.SessionControlRequest{Action: "seen", Seen: &appwire.SessionSeenSetParams{Sessions: marks}}},
	} {
		t.Run(name, func(t *testing.T) { requireProjectRefusal(t, owner, request) })
	}
	if after, err := owner.cfg.SessionSeen.Snapshot(); err != nil || len(after.Records) != 0 {
		t.Fatalf("partial write on refusal: %+v %v", after, err)
	}
	caller.ProjectManager = true
	ctx := context.WithValue(t.Context(), sessionBindingContextKey{}, appwire.SessionBinding{Ref: caller.Ref, BindingID: "authenticated-binding"})
	control := appwire.SessionControlRequest{Action: "seen", Seen: &appwire.SessionSeenSetParams{Sessions: marks[:1]}}
	if got, err := owner.Invoke(ctx, caller, appwire.SessionOperationRequest{Control: &control}); err != nil || !got.Control.Seen.Changed {
		t.Fatalf("in-project write: %+v %v", got, err)
	}
}

func TestManagerHumanControlsAttributionAndClosedUnion(t *testing.T) {
	const managerRef = "local:manager"
	w := NewWebServer(testWebConfig(t, hubcore.WebConfig{HubID: "hub-test", Archive: closeOnCleanup(t, hubcore.NewArchiveStore(filepath.Join(t.TempDir(), "archive.db"))), PinSections: closeOnCleanup(t, hubcore.NewPinSectionStore(filepath.Join(t.TempDir(), "pins.db"))), SessionSeen: closeOnCleanup(t, hubcore.NewSessionSeenStore(filepath.Join(t.TempDir(), "seen.db")))}))
	w.injectMetasForTest([]schema.SessionMeta{topLevelMeta("session-a")})
	o := &sessionOperations{cfg: w.cfg, sources: w.sources, navigation: w.navigation, resolve: w.resolveTopLevelSessionRef}
	caller := appwire.ManagerView{Ref: managerRef, InstanceID: "manager-instance", Manager: true}
	ctx := context.WithValue(t.Context(), sessionBindingContextKey{}, appwire.SessionBinding{Ref: managerRef, InstanceID: caller.InstanceID, HubID: "hub-test", BindingID: "authenticated-binding"})
	archive := &appwire.ArchiveParams{Kind: appwire.ArchiveTargetSession, ID: "local:session-a", Archived: true}
	bad := appwire.SessionOperationRequest{Control: &appwire.SessionControlRequest{Action: "archive", Archive: archive, Seen: &appwire.SessionSeenSetParams{}}}
	before := controlStoresSnapshot(t, w)
	if _, err := o.Invoke(ctx, caller, bad); err == nil {
		t.Fatal("multiple typed payloads accepted")
	}
	if after := controlStoresSnapshot(t, w); !reflect.DeepEqual(after, before) {
		t.Fatalf("rejected mixed payload mutated state: before=%v after=%v", before, after)
	}
	response, err := o.Invoke(ctx, caller, appwire.SessionOperationRequest{Control: &appwire.SessionControlRequest{Action: "archive", Archive: archive}})
	if err != nil || response.Control == nil || response.Control.Archive == nil {
		t.Fatalf("Manager archive response=%+v err=%v", response, err)
	}
	if response.Actor.Kind != "manager" || response.Actor.ManagerRef != managerRef || response.Control.Actor != response.Actor {
		t.Fatalf("authenticated control actor lost: operation=%+v control=%+v", response.Actor, response.Control.Actor)
	}
	decisions, err := w.cfg.Archive.Decisions()
	if err != nil {
		t.Fatal(err)
	}
	if !decisions[hubcore.ArchiveKey{Kind: "session", ID: "session-a"}] {
		t.Fatalf("Manager archive did not reach archive store: %+v", decisions)
	}
	archive.Archived = false
	if _, err := o.Invoke(ctx, caller, appwire.SessionOperationRequest{Control: &appwire.SessionControlRequest{Action: "archive", Archive: archive}}); err != nil {
		t.Fatalf("Manager unarchive: %v", err)
	}
	decisions, err = w.cfg.Archive.Decisions()
	if err != nil {
		t.Fatal(err)
	}
	if decisions[hubcore.ArchiveKey{Kind: "session", ID: "session-a"}] {
		t.Fatalf("archive boolean did not unarchive: %+v", decisions)
	}
	for name, marks := range map[string][]appwire.SessionSeenMark{
		"exclusive": {{Ref: "local:session-a", SeenThrough: time.Now().Add(-time.Minute).UnixMilli(), Unread: true}},
		"future":    {{Ref: "local:session-a", SeenThrough: time.Now().Add(48 * time.Hour).UnixMilli()}},
		"over_500":  make([]appwire.SessionSeenMark, 501),
	} {
		t.Run(name, func(t *testing.T) {
			before := controlStoresSnapshot(t, w)
			_, err := o.Invoke(ctx, caller, appwire.SessionOperationRequest{Control: &appwire.SessionControlRequest{Action: "seen", Seen: &appwire.SessionSeenSetParams{Sessions: marks}}})
			if err == nil {
				t.Fatal("invalid seen marks accepted")
			}
			if after := controlStoresSnapshot(t, w); !reflect.DeepEqual(after, before) {
				t.Fatalf("rejected seen marks changed store: before=%v after=%v", before, after)
			}
		})
	}
}

func TestManagerHumanControlsClearWhitespaceGuard(t *testing.T) {
	w := NewWebServer(hubcore.WebConfig{Past: hubcore.NewPastIndex("")})
	params := appwire.ThreadClearParams{Ref: "local:missing", ClientMutationID: " ", ExpectedInstanceID: " "}
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	_, humanErr := w.appRPC.Router().Dispatch(t.Context(), appwire.Request{ID: appwire.NewIntID(1), Method: appwire.MethodThreadClear, Params: raw})
	_, managerErr := (&sessionOperations{cfg: w.cfg, sources: w.sources}).Control(t.Context(), appwire.SessionControlRequest{Action: "clear", Clear: &params})
	if humanErr == nil || managerErr == nil {
		t.Fatalf("whitespace clear guard changed: human=%v Manager=%v", humanErr, managerErr)
	}
	// The contract is that a Manager refusal names the same reason as the human
	// one, not that either carries a particular phrasing.
	if human, manager := appserver.WireError(humanErr), appserver.WireError(managerErr); human.Code != manager.Code || human.Message != manager.Message {
		t.Fatalf("human and Manager disagree on the whitespace clear refusal: human=%v Manager=%v", humanErr, managerErr)
	}
}

func TestManagerStopModesOwners(t *testing.T) {
	cases := []struct {
		name, method string
		request      appwire.SessionStopRequest
		argument     any
	}{
		{"interrupt", appwire.MethodTurnInterrupt, appwire.SessionStopRequest{Mode: "interrupt", Interrupt: &appwire.TurnInterruptParams{Ref: "local:missing", ClientMutationID: "stop-1", ExpectedInstanceID: "missing"}}, appwire.TurnInterruptParams{Ref: "local:missing", ClientMutationID: "stop-1", ExpectedInstanceID: "missing"}},
		{"delegate", appwire.MethodEvenerDelegateStop, appwire.SessionStopRequest{Mode: "delegate", Delegate: &appwire.DelegateStopParams{Ref: "local:missing", DelegateID: "dlg_missing"}}, appwire.DelegateStopParams{Ref: "local:missing", DelegateID: "dlg_missing"}},
		{"owned_delegate", appwire.MethodEvenerJobsStop, appwire.SessionStopRequest{Mode: "owned_delegate", OwnedDelegate: &appwire.SessionOwnedDelegateStopParams{Ref: "local:missing", DelegateID: "dlg_missing"}}, appwire.SessionStopRequest{Mode: "owned_delegate", OwnedDelegate: &appwire.SessionOwnedDelegateStopParams{Ref: "local:missing", DelegateID: "dlg_missing"}}},
		{"job", appwire.MethodEvenerJobsStop, appwire.SessionStopRequest{Mode: "job", Job: &appwire.SessionJobStopParams{Ref: "local:missing", JobID: "job_missing"}}, appwire.SessionStopRequest{Mode: "job", Job: &appwire.SessionJobStopParams{Ref: "local:missing", JobID: "job_missing"}}},
		{"shutdown", appwire.MethodThreadShutdown, appwire.SessionStopRequest{Mode: "shutdown", Shutdown: &appwire.ThreadShutdownParams{Ref: "local:missing"}}, appwire.ThreadShutdownParams{Ref: "local:missing"}},
		{"force_stop", appwire.MethodEvenerThreadForceStop, appwire.SessionStopRequest{Mode: "force_stop", ForceStop: &appwire.ThreadForceStopParams{Ref: "local:missing"}}, appwire.ThreadForceStopParams{Ref: "local:missing"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			newFixture := func() *WebServer {
				return NewWebServer(testWebConfig(t, hubcore.WebConfig{Archive: closeOnCleanup(t, hubcore.NewArchiveStore(t.TempDir()+"/archive.db")), PinSections: closeOnCleanup(t, hubcore.NewPinSectionStore(t.TempDir()+"/pins.db")), SessionSeen: closeOnCleanup(t, hubcore.NewSessionSeenStore(t.TempDir()+"/seen.db"))}))
			}
			human, manager := newFixture(), newFixture()
			for _, w := range []*WebServer{human, manager} {
				if err := w.cfg.Archive.Set("", "session", "session-a", true, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			beforeHuman, beforeManager := controlStoresSnapshot(t, human), controlStoresSnapshot(t, manager)
			raw, err := json.Marshal(tc.argument)
			if err != nil {
				t.Fatal(err)
			}
			_, humanErr := human.appRPC.Router().Dispatch(t.Context(), appwire.Request{ID: appwire.NewIntID(1), Method: tc.method, Params: raw})
			owner := &sessionOperations{cfg: manager.cfg, sources: manager.sources}
			requireProjectRefusal(t, owner, appwire.SessionOperationRequest{Stop: &tc.request})
			_, managerErr := owner.Stop(t.Context(), tc.request)
			if humanErr == nil || managerErr == nil {
				t.Fatalf("missing owner accepted stop: human=%v Manager=%v", humanErr, managerErr)
			}
			humanWire, managerWire := appserver.WireError(humanErr), appserver.WireError(managerErr)
			if humanWire.Code != managerWire.Code || humanWire.Message != managerWire.Message {
				t.Fatalf("human stop refusal=%v Manager stop refusal=%v", humanWire, managerWire)
			}
			if after := controlStoresSnapshot(t, human); !reflect.DeepEqual(beforeHuman, after) {
				t.Fatalf("human %s refused after changing persisted state", tc.name)
			}
			if after := controlStoresSnapshot(t, manager); !reflect.DeepEqual(beforeManager, after) {
				t.Fatalf("Manager %s refused after changing persisted state", tc.name)
			}
		})
	}
}

// The source keeps distinct session-owned rows. These tests check hub routing
// and refusal; agent/session_tools_hub_job_stop_test.go checks the real owner.
type qualifiedJobStopSource struct {
	*scriptedAppSource
	contexts     map[string]appwire.SessionActivityContext
	jobs         map[string]appwire.JobActivityJob
	delegates    map[string]string
	rows         []appwire.SessionDelegate
	lastOwnerRef string
}

func (s *qualifiedJobStopSource) ThreadDelegatesList(_ context.Context, params appwire.SessionActivityListParams) (appwire.SessionDelegatesResponse, error) {
	return appwire.SessionDelegatesResponse{Context: s.contexts[params.Ref], Scope: params.Scope, Delegates: s.rows, Page: appwire.SessionActivityPage{Complete: true}}, nil
}

func (s *qualifiedJobStopSource) ThreadActivityRead(_ context.Context, params appwire.SessionActivityReadParams) (appwire.SessionActivitySummary, error) {
	context, ok := s.contexts[params.Ref]
	if !ok {
		return appwire.SessionActivitySummary{}, appwire.SessionUnavailable("thread unavailable")
	}
	return appwire.SessionActivitySummary{Context: context}, nil
}

func (s *qualifiedJobStopSource) JobGet(_ context.Context, params appwire.JobsGetParams) (appwire.JobsGetResponse, error) {
	job, ok := s.jobs[params.JobID]
	if !ok {
		return appwire.JobsGetResponse{}, appwire.InvalidParams("job not found")
	}
	return appwire.JobsGetResponse{Data: job}, nil
}

func (s *qualifiedJobStopSource) StopJob(_ context.Context, request appwire.SessionStopRequest) (appwire.SessionStopResponse, error) {
	if request.OwnedDelegate != nil {
		s.lastOwnerRef = request.OwnedDelegate.Ref
		id := request.OwnedDelegate.DelegateID
		s.delegates[id] = "stopping"
		return appwire.SessionStopResponse{Job: &appwire.SessionJobStopResponse{JobID: id, Status: "stopping", Outcome: "stop_requested"}}, nil
	}
	if request.Job == nil {
		return appwire.SessionStopResponse{}, appwire.InvalidParams("job required")
	}
	s.lastOwnerRef = request.Job.Ref
	job := s.jobs[request.Job.JobID]
	job.Status = "cancelled"
	job.Terminal = true
	s.jobs[request.Job.JobID] = job
	return appwire.SessionStopResponse{Job: &appwire.SessionJobStopResponse{JobID: job.JobID, Status: job.Status, Outcome: "cancelled_by_request"}}, nil
}

func TestProjectManagerChecksStopOwnerAndDelegate(t *testing.T) {
	owner, _, _, caller := managerReadFixture(t)
	managerProjectFixture(t, owner)
	const ref = "local:shared"
	source := &qualifiedJobStopSource{
		scriptedAppSource: &scriptedAppSource{id: "local"},
		contexts: map[string]appwire.SessionActivityContext{
			ref: {Ref: ref, SessionID: "shared", RootRef: caller.Ref, DelegateID: "dlg_child", AncestryKnown: true},
		},
		jobs: map[string]appwire.JobActivityJob{
			"job_a": {JobID: "job_a", OwnerRef: ref, OwnerSessionID: "shared", Type: "shell"},
		},
		delegates: map[string]string{"dlg_child": "running"},
	}
	owner.sources = appsource.NewRegistry()
	owner.sources.Add(source)
	job := appwire.SessionOperationRequest{Stop: &appwire.SessionStopRequest{Mode: "job", Job: &appwire.SessionJobStopParams{Ref: ref, JobID: "job_a"}}}
	delegate := appwire.SessionOperationRequest{Stop: &appwire.SessionStopRequest{Mode: "owned_delegate", OwnedDelegate: &appwire.SessionOwnedDelegateStopParams{Ref: ref, DelegateID: "dlg_child"}}}
	single := appwire.SessionOperationRequest{Stop: &appwire.SessionStopRequest{Mode: "delegate", Delegate: &appwire.DelegateStopParams{Ref: ref, DelegateID: "dlg_child"}}}
	for _, request := range []appwire.SessionOperationRequest{job, delegate, single} {
		requireProjectRefusal(t, owner, request)
	}
	source.contexts[ref] = appwire.SessionActivityContext{Ref: ref, SessionID: "shared", RootRef: ref, AncestryKnown: true}
	source.rows = []appwire.SessionDelegate{
		{DelegateID: "dlg_child", RootRef: ref, OwnerRef: ref, ChildRef: "local:child"},
		{DelegateID: "dlg_nested", ParentDelegateID: "dlg_child", RootRef: ref, OwnerRef: "local:child", ChildRef: "local:excluded"},
	}
	requireProjectRefusal(t, owner, delegate)
	requireProjectRefusal(t, owner, single)
	web := NewWebServer(testWebConfig(t, hubcore.WebConfig{}))
	home := schema.EnvironmentInfo{WorkingDir: t.TempDir()}
	web.injectMetasForTest([]schema.SessionMeta{
		{ID: "manager", Manager: true, ProjectManager: true, EnvInfo: home},
		{ID: "shared", EnvInfo: home},
		{ID: "child", ParentSessionID: "shared", IsSubagent: true, EnvInfo: home},
		{ID: "excluded", ParentSessionID: "child", IsSubagent: true, EnvInfo: schema.EnvironmentInfo{WorkingDir: t.TempDir()}},
	})
	owner.cfg, owner.navigation = web.cfg, web.navigation
	requireProjectRefusal(t, owner, delegate)
	if source.lastOwnerRef != "" || source.jobs["job_a"].Terminal || source.delegates["dlg_child"] != "running" {
		t.Fatalf("excluded owner reached stop: %+v", source)
	}
	caller.ProjectManager = true
	listed := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Activity: &appwire.SessionActivityRequest{Ref: ref, Resource: appwire.SessionActivityResourceDelegates}}).Activity.Delegates.Delegates
	if len(listed) != 1 || listed[0].ChildRef != "local:child" {
		t.Errorf("scoped delegates = %+v", listed)
	}
	managerInvoke(t, owner, caller, job)
	if source.lastOwnerRef != ref || !source.jobs["job_a"].Terminal {
		t.Fatal("eligible job not stopped")
	}
	source.rows[1].ParentDelegateID = ""
	source.rows[1].OwnerRef = ref
	managerInvoke(t, owner, caller, delegate)
	if source.delegates["dlg_child"] != "stopping" {
		t.Fatal("eligible delegate not stopped")
	}
}

func TestManagerStopOwnedDelegateResolvedOwnerRef(t *testing.T) {
	source := &qualifiedJobStopSource{
		scriptedAppSource: &scriptedAppSource{id: "local"},
		contexts: map[string]appwire.SessionActivityContext{
			"local:root":  {Ref: "local:root", SessionID: "root", RootRef: "local:root", AncestryKnown: true},
			"local:child": {Ref: "local:child", SessionID: "child", RootRef: "local:root", DelegateID: "dlg_child", AncestryKnown: true},
		},
		delegates: map[string]string{"dlg_child": "running", "dlg_other": "running"},
	}
	registry := appsource.NewRegistry()
	registry.Add(source)
	stop := func(id string) (appwire.SessionStopResponse, error) {
		return (&sessionOperations{cfg: hubcore.WebConfig{}, sources: registry}).Stop(t.Context(), appwire.SessionStopRequest{
			Mode: "owned_delegate", OwnedDelegate: &appwire.SessionOwnedDelegateStopParams{Ref: "local:child", DelegateID: id},
		})
	}
	before := source.delegates["dlg_other"]
	if _, err := stop("dlg_other"); err == nil || source.delegates["dlg_other"] != before || source.lastOwnerRef != "" {
		t.Fatalf("foreign descendant stop changed state: err=%v delegates=%v", err, source.delegates)
	}
	result, err := stop("dlg_child")
	if err != nil || result.Job == nil || result.Job.JobID != "dlg_child" || source.delegates["dlg_child"] != "stopping" || source.lastOwnerRef != "local:root" {
		t.Fatalf("owned delegate stop=%+v err=%v owner=%q", result, err, source.lastOwnerRef)
	}
}

func TestManagerStopJobResolvedOwnerRef(t *testing.T) {
	for _, tc := range []struct {
		name, ref, jobID, ownerRef string
		accepted                   bool
	}{
		{"own", "local:manager", "job_manager", "local:manager", true},
		{"other", "local:worker", "job_worker", "local:worker", true},
		{"owned_delegate_child", "local:child", "job_child", "local:manager", true},
		{"foreign_job", "local:manager", "job_worker", "", false},
		{"unknown_job", "local:manager", "job_unknown", "", false},
		{"terminal_job", "local:manager", "job_terminal", "", false},
		{"non_shell", "local:manager", "job_delegate", "", false},
		{"watch", "local:manager", "watch_a", "", false},
		{"wrong_prefix", "local:manager", "dlg_child", "", false},
		{"unreachable_session", "local:unreachable", "job_manager", "", false},
		{"unreachable_source", "other:worker", "job_worker", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := &qualifiedJobStopSource{
				scriptedAppSource: &scriptedAppSource{id: "local"},
				contexts: map[string]appwire.SessionActivityContext{
					"local:manager": {Ref: "local:manager", SessionID: "manager", RootRef: "local:manager", AncestryKnown: true},
					"local:worker":  {Ref: "local:worker", SessionID: "worker", RootRef: "local:worker", AncestryKnown: true},
					"local:child":   {Ref: "local:child", SessionID: "child", RootRef: "local:manager", DelegateID: "dlg_child", AncestryKnown: true},
				},
				jobs: map[string]appwire.JobActivityJob{
					"job_manager":  {JobID: "job_manager", OwnerRef: "local:manager", OwnerSessionID: "manager", Type: "shell", Status: "running"},
					"job_worker":   {JobID: "job_worker", OwnerRef: "local:worker", OwnerSessionID: "worker", Type: "shell", Status: "running"},
					"job_child":    {JobID: "job_child", OwnerRef: "local:child", OwnerSessionID: "child", Type: "shell", Status: "running"},
					"job_terminal": {JobID: "job_terminal", OwnerRef: "local:manager", OwnerSessionID: "manager", Type: "shell", Status: "completed", Terminal: true},
					"job_delegate": {JobID: "job_delegate", OwnerRef: "local:manager", OwnerSessionID: "manager", Type: "delegate", Status: "running"},
				},
			}
			registry := appsource.NewRegistry()
			registry.Add(source)
			before, err := json.Marshal(source.jobs)
			if err != nil {
				t.Fatal(err)
			}
			result, err := (&sessionOperations{cfg: hubcore.WebConfig{}, sources: registry}).Stop(t.Context(), appwire.SessionStopRequest{Mode: "job", Job: &appwire.SessionJobStopParams{Ref: tc.ref, JobID: tc.jobID}})
			if tc.accepted {
				if err != nil || result.Job == nil || result.Job.Status != "cancelled" || source.lastOwnerRef != tc.ownerRef || !source.jobs[tc.jobID].Terminal {
					t.Fatalf("resolved stop=%+v err=%v owner=%q jobs=%v", result, err, source.lastOwnerRef, source.jobs)
				}
				return
			}
			if err == nil || source.lastOwnerRef != "" {
				t.Fatalf("rejected stop=%+v err=%v owner=%q", result, err, source.lastOwnerRef)
			}
			after, err := json.Marshal(source.jobs)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before, after) {
				t.Fatalf("rejected stop changed statuses: before=%s after=%s", before, after)
			}
		})
	}
}

type controlOwnerCall struct {
	method string
	params any
}

type controlPayloadRecordingSource struct {
	*scriptedAppSource
	calls []controlOwnerCall
}

func (s *controlPayloadRecordingSource) record(method string, params any) {
	s.calls = append(s.calls, controlOwnerCall{method: method, params: params})
}

func (s *controlPayloadRecordingSource) ResolveSandboxEscalation(_ context.Context, p appwire.SandboxEscalationResolveParams) error {
	s.record(appwire.MethodEvenerSandboxEscalationResolve, p)
	return nil
}
func (s *controlPayloadRecordingSource) ResumeThread(_ context.Context, p appwire.ThreadResumeParams) (appwire.ThreadResumeResponse, error) {
	s.record(appwire.MethodThreadResume, p)
	return appwire.ThreadResumeResponse{Thread: s.thread}, nil
}
func (s *controlPayloadRecordingSource) ClearThread(_ context.Context, p appwire.ThreadClearParams) (appwire.ThreadClearResponse, error) {
	s.record(appwire.MethodThreadClear, p)
	return appwire.ThreadClearResponse{}, nil
}
func (s *controlPayloadRecordingSource) SetThreadModel(_ context.Context, p appwire.ThreadModelSetParams) error {
	s.record(appwire.MethodThreadModelSet, p)
	return nil
}
func (s *controlPayloadRecordingSource) SetThreadVisionModel(_ context.Context, p appwire.ThreadVisionModelSetParams) error {
	s.record(appwire.MethodThreadVisionModelSet, p)
	return nil
}
func (s *controlPayloadRecordingSource) SetThreadReasoningEffort(_ context.Context, p appwire.ThreadReasoningEffortSetParams) error {
	s.record(appwire.MethodThreadReasoningEffortSet, p)
	return nil
}
func (s *controlPayloadRecordingSource) CompactThread(_ context.Context, p appwire.ThreadCompactStartParams) error {
	s.record(appwire.MethodThreadCompactStart, p)
	return nil
}
func (s *controlPayloadRecordingSource) DrainAsSteer(_ context.Context, p appwire.TurnDrainAsSteerParams) (appwire.TurnDrainAsSteerResponse, error) {
	s.record(appwire.MethodTurnDrainAsSteer, p)
	return appwire.TurnDrainAsSteerResponse{}, nil
}
func (s *controlPayloadRecordingSource) PromoteQueuedAsSteer(_ context.Context, p appwire.TurnPromoteQueuedAsSteerParams) (appwire.TurnPromoteQueuedAsSteerResponse, error) {
	s.record(appwire.MethodTurnPromoteQueuedAsSteer, p)
	return appwire.TurnPromoteQueuedAsSteerResponse{}, nil
}
func (s *controlPayloadRecordingSource) CancelQueued(_ context.Context, p appwire.TurnCancelQueuedParams) (appwire.TurnCancelQueuedResponse, error) {
	s.record(appwire.MethodTurnCancelQueued, p)
	return appwire.TurnCancelQueuedResponse{}, nil
}
func (s *controlPayloadRecordingSource) GoalSet(_ context.Context, p appwire.GoalSetParams) (appwire.GoalSetResponse, error) {
	s.record(appwire.MethodGoalSet, p)
	return appwire.GoalSetResponse{}, nil
}
func (s *controlPayloadRecordingSource) NotesHumanSet(_ context.Context, p appwire.NotesHumanSetParams) (appwire.NotesHumanSetResponse, error) {
	s.record(appwire.MethodNotesHumanSet, p)
	return appwire.NotesHumanSetResponse{}, nil
}
func (s *controlPayloadRecordingSource) UrlsRemove(_ context.Context, p appwire.UrlsRemoveParams) (appwire.UrlsRemoveResponse, error) {
	s.record(appwire.MethodUrlsRemove, p)
	return appwire.UrlsRemoveResponse{}, nil
}

// These thirteen actions have separate refusal-parity tests. This test reaches
// their actual guarded owner boundary and checks every input field, without
// simulating a successful daemon mutation in thirteen separate fixtures.
func TestManagerHumanControlOwnerPayloadParity(t *testing.T) {
	const ref = "peer:payload-session"
	cases := []struct {
		method  string
		request appwire.SessionControlRequest
	}{
		{appwire.MethodEvenerSandboxEscalationResolve, appwire.SessionControlRequest{Action: "approval", Approval: &appwire.SandboxEscalationResolveParams{Ref: ref, ThreadID: "payload-session", EscalationID: "escalation-7", Approve: true}}},
		{appwire.MethodThreadResume, appwire.SessionControlRequest{Action: "resume", Resume: &appwire.ThreadResumeParams{Ref: ref, Session: "payload-session"}}},
		{appwire.MethodThreadClear, appwire.SessionControlRequest{Action: "clear", Clear: &appwire.ThreadClearParams{Ref: ref, ClientMutationID: "clear-7", ExpectedInstanceID: "instance-7"}}},
		{appwire.MethodThreadModelSet, appwire.SessionControlRequest{Action: "model", Model: &appwire.ThreadModelSetParams{Ref: ref, ModelProvider: "openai", Model: "gpt-5"}}},
		{appwire.MethodThreadVisionModelSet, appwire.SessionControlRequest{Action: "vision_model", VisionModel: &appwire.ThreadVisionModelSetParams{Ref: ref, VisionModel: "openai/gpt-5"}}},
		{appwire.MethodThreadReasoningEffortSet, appwire.SessionControlRequest{Action: "reasoning_effort", ReasoningEffort: &appwire.ThreadReasoningEffortSetParams{Ref: ref, ReasoningEffort: "high"}}},
		{appwire.MethodThreadCompactStart, appwire.SessionControlRequest{Action: "compact", Compact: &appwire.ThreadCompactStartParams{Ref: ref}}},
		{appwire.MethodTurnDrainAsSteer, appwire.SessionControlRequest{Action: "drain_queue", DrainQueue: &appwire.TurnDrainAsSteerParams{Ref: ref, ClientMutationID: "drain-7", ExpectedInstanceID: "instance-7", ExpectedQueueRevision: 19, Input: []appwire.InputItem{{Type: "text", Text: "do not drop this input"}}}}},
		{appwire.MethodTurnPromoteQueuedAsSteer, appwire.SessionControlRequest{Action: "promote_queued", PromoteQueued: &appwire.TurnPromoteQueuedAsSteerParams{Ref: ref, Index: 3, ClientMutationID: "promote-7", ExpectedInstanceID: "instance-7", ExpectedEntryID: "entry-7"}}},
		{appwire.MethodTurnCancelQueued, appwire.SessionControlRequest{Action: "cancel_queued", CancelQueued: &appwire.TurnCancelQueuedParams{Ref: ref, Index: 4, ClientMutationID: "cancel-7", ExpectedInstanceID: "instance-7", ExpectedEntryID: "entry-8"}}},
		{appwire.MethodGoalSet, appwire.SessionControlRequest{Action: "goal", Goal: &appwire.GoalSetParams{Ref: ref, Objective: "complete the payload check"}}},
		{appwire.MethodNotesHumanSet, appwire.SessionControlRequest{Action: "human_notes", HumanNotes: &appwire.NotesHumanSetParams{Ref: ref, ClientMutationID: "notes-7", ExpectedInstanceID: "instance-7", Note: "retain the whole note"}}},
		{appwire.MethodUrlsRemove, appwire.SessionControlRequest{Action: "remove_url", RemoveURL: &appwire.UrlsRemoveParams{Ref: ref, ClientMutationID: "url-7", ExpectedInstanceID: "instance-7", ID: "url-entry-7"}}},
	}
	for _, tc := range cases {
		t.Run(tc.request.Action, func(t *testing.T) {
			source := &controlPayloadRecordingSource{scriptedAppSource: &scriptedAppSource{
				id: "peer",
				thread: appwire.Thread{ID: "payload-session", Evener: appwire.EvenerThread{
					Ref: ref, Capabilities: appwire.ThreadCapabilities{Clear: true, Compact: true, ChangeModel: true, ChangeVisionModel: true, Goal: true, SharedNotes: true},
				}},
			}}
			web := NewWebServer(testWebConfig(t, hubcore.WebConfig{}))
			web.sources.Add(source)
			owner := &sessionOperations{cfg: web.cfg, sources: web.sources, navigation: web.navigation, resolve: web.resolveTopLevelSessionRef}

			// Compare the serialized literal, not a value reconstructed by the
			// dispatch adapter under test. This also checks the union JSON decode.
			rawUnion, err := json.Marshal(appwire.SessionOperationRequest{Control: &tc.request})
			if err != nil {
				t.Fatal(err)
			}
			var encoded struct {
				Control map[string]json.RawMessage `json:"control"`
			}
			if err := json.Unmarshal(rawUnion, &encoded); err != nil {
				t.Fatal(err)
			}
			want := encoded.Control[tc.request.Action]
			if len(want) == 0 {
				t.Fatalf("missing typed payload for %s", tc.request.Action)
			}
			var decoded appwire.SessionOperationRequest
			if err := json.Unmarshal(rawUnion, &decoded); err != nil {
				t.Fatalf("Manager union rejected %s: %v", tc.request.Action, err)
			}
			if _, err := owner.Control(t.Context(), *decoded.Control); err != nil {
				t.Fatalf("Manager owner %s: %v", tc.request.Action, err)
			}
			if _, err := web.appRPC.Router().Dispatch(t.Context(), appwire.Request{ID: appwire.NewIntID(1), Method: tc.method, Params: want}); err != nil {
				t.Fatalf("human RPC owner %s: %v", tc.request.Action, err)
			}
			if len(source.calls) != 2 {
				t.Fatalf("owner received %d calls, want Manager and human: %+v", len(source.calls), source.calls)
			}
			for i, call := range source.calls {
				if call.method != tc.method {
					t.Fatalf("owner call %d method=%q, want %q", i, call.method, tc.method)
				}
				got, err := json.Marshal(call.params)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(got, want) {
					t.Fatalf("owner call %d payload=%s, want exact typed payload %s", i, got, want)
				}
			}
		})
	}
}

func TestManagerRemoteInputRequiresIdentifiedBridge(t *testing.T) {
	for _, tc := range []struct {
		name   string
		bridge bool
		peer   string
		caller string
		method string
		proof  *appwire.SessionActorProof
		code   int
	}{
		{name: "human", caller: "local:manager", code: appwire.CodeInvalidRequest},
		{name: "unidentified bridge", bridge: true, caller: "local:manager", code: appwire.CodeInvalidRequest},
		{name: "missing caller", bridge: true, peer: "hub-a", code: appwire.CodeInvalidParams},
		{name: "nonlocal caller", bridge: true, peer: "hub-a", caller: "elsewhere:manager", code: appwire.CodeInvalidParams},
		{name: "local peer alias", bridge: true, peer: "local", caller: "local:manager", code: appwire.CodeInvalidRequest},
		{name: "malformed peer", bridge: true, peer: "hub:a", caller: "local:manager", code: appwire.CodeInvalidRequest},
		{name: "forged nested proof", bridge: true, peer: "hub-a", caller: "local:manager", method: appwire.MethodTurnStart, proof: &appwire.SessionActorProof{CallerRef: "local:forged"}, code: appwire.CodeInvalidParams},
		{name: "unsupported method", bridge: true, peer: "hub-a", caller: "local:manager", method: appwire.MethodThreadShutdown, code: appwire.CodeMethodNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hub := newHubRPCTestServer(t, testWebConfig(t, hubcore.WebConfig{StateDir: t.TempDir(), HubID: "hub-b"}))
			defer hub.Close()
			headers := http.Header{}
			if tc.bridge {
				headers.Set(bridgeOriginHeader, "1")
			}
			client := dialHubRPCWithHeaders(t, hub, headers)
			defer client.Close()
			mustInitializeHubClient(t, client)
			if tc.peer != "" {
				if _, err := client.IdentifySessionToolsPeer(t.Context(), appwire.SessionToolsPeerParams{HubID: tc.peer}); err != nil {
					t.Fatal(err)
				}
			}
			params, err := json.Marshal(appwire.TurnStartParams{Ref: "local:worker", ClientMutationID: "refused", Input: []appwire.InputItem{{Type: "text", Text: "sentinel"}}, ManagerProof: tc.proof})
			if err != nil {
				t.Fatal(err)
			}
			var response appwire.EmptyResponse
			err = client.Request(t.Context(), appwire.MethodHubSessionToolsInput, appwire.SessionToolsInput{CallerRef: tc.caller, Method: tc.method, Params: params}, &response)
			assertWireCode(t, err, tc.code)
		})
	}
}
