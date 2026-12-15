package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/internal/transcriptindex"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
	daemonserver "primeradiant.com/evener/server"
)

// These tests cross the actual daemon websocket, canonical relay and bound
// Manager operation. Channel deliveries and closure order the assertions.
func TestManagerObservationRecordedCompletionCut(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	const ref, instance = "local:manager-workspace", "manager-instance"
	daemon := daemonserver.NewServer(daemonserver.ServerConfig{HubToken: "test-token"})
	defer daemon.Close()
	identity, err := daemonserver.PrepareAppIdentityForRef("local", instance, ref, "")
	if err != nil {
		t.Fatal(err)
	}
	daemon.ReplaceAppIdentity(identity.WithBootGeneration("7@manager"), nil)
	upstream := httptest.NewServer(http.HandlerFunc(daemon.AppServer().ServeWebSocket))
	defer upstream.Close()
	entry := withSyntheticIdentity(rendezvous.Entry{Protocol: appwire.ProtocolVersion, Endpoint: upstream.URL, SourceID: "local", ThreadID: instance, SessionID: instance, WorkspaceRef: ref, InstanceID: instance, HubToken: "test-token"})
	source := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
		return []appsource.LocalDaemonEntry{{Entry: entry, SessionID: instance, Manager: true}}
	}, upstream.Client())
	configureObservationTargetSessionTools(daemon, source)
	sources := appsource.NewRegistry()
	sources.Add(source)
	cfg := testWebConfig(t, hubcore.WebConfig{HubID: "hub-test"})
	server := appserver.NewServer(appserver.ServerConfig{})
	owner := &sessionOperations{cfg: cfg, sources: sources, relays: newHubRelay(server, cfg, sources), server: server}
	appserver.HandleTyped(server.Router(), appwire.MethodThreadRead, owner.Read)
	binding := &boundSessionOperations{owner: owner, local: source, binding: appwire.SessionBinding{Ref: ref, InstanceID: instance, HubID: "hub-test", BindingID: "binding"}}
	for _, invalid := range []string{"unknown", "assistant.tool"} {
		if _, err := binding.Watch(ctx, appwire.SessionWatchRequest{Ref: ref, Events: []string{invalid}}); err == nil {
			t.Fatalf("unsupported selector %q accepted", invalid)
		}
	}
	updates, err := binding.Watch(ctx, appwire.SessionWatchRequest{Ref: ref, Completion: true})
	if err != nil {
		t.Fatalf("completion watch through real connection: %v", err)
	}
	var initial appwire.SessionWatchUpdate
	select {
	case got, ok := <-updates:
		initial = got
		if !ok || initial.Snapshot == nil || initial.Metadata.InstanceID != instance {
			t.Fatalf("initial snapshot=%+v, open=%t", initial, ok)
		}
	case <-ctx.Done():
		t.Fatal("initial observation blocked")
	}
	if n := daemon.AppServer().SubscriberCount(ref); n != 1 {
		t.Fatalf("canonical upstream subscriptions=%d, want 1", n)
	}
	falseValue, trueValue := false, true
	for _, observation := range []struct {
		id       string
		accepted *bool
		reason   string
	}{
		{"rejected-done", &falseValue, "done"},
		{"accepted-wait", &trueValue, "wait"},
		{"accepted-done", &trueValue, "done"},
	} {
		item := managerEchoObservationItem(t, observation.id, observation.reason, *observation.accepted)
		daemon.AppServer().Broadcast(ref, appwire.NotifyHistoryUpdated, appwire.HistoryUpdatedParams{
			Ref: ref, ThreadID: instance, Items: []appwire.ThreadItem{item},
		})
		select {
		case got, open := <-updates:
			if !open || got.Event != "communicate" || got.Metadata.EntryID != item.TranscriptKey || got.Metadata.TerminalAccepted == nil || *got.Metadata.TerminalAccepted != *observation.accepted || got.Metadata.EndReason != observation.reason || got.Metadata.GenerationID != initial.Metadata.GenerationID {
				t.Fatalf("recorded observation lost verdict %+v: %+v, open=%t", observation, got, open)
			}
		case <-ctx.Done():
			t.Fatal("recorded observation not delivered across relay")
		}
	}
}

func TestManagerRemoteObservationWatchRequiresNegotiatedSessionTools(t *testing.T) {
	for _, supported := range []bool{false, true} {
		t.Run(fmt.Sprintf("session-tools-%t", supported), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			const managerRef, instance = "local:manager-workspace", "manager-instance"
			daemon := daemonserver.NewServer(daemonserver.ServerConfig{HubToken: "test-token"})
			defer daemon.Close()
			identity, err := daemonserver.PrepareAppIdentityForRef("local", instance, managerRef, "")
			if err != nil {
				t.Fatal(err)
			}
			daemon.ReplaceAppIdentity(identity.WithBootGeneration("7@manager"), nil)
			upstream := httptest.NewServer(http.HandlerFunc(daemon.AppServer().ServeWebSocket))
			defer upstream.Close()
			entry := rendezvous.Entry{Protocol: appwire.ProtocolVersion, Endpoint: upstream.URL, SourceID: "local", ThreadID: instance, SessionID: instance, WorkspaceRef: managerRef, InstanceID: instance, HubToken: "test-token"}
			local := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
				return []appsource.LocalDaemonEntry{{Entry: entry, SessionID: instance, Manager: true}}
			}, upstream.Client())
			configureObservationTargetSessionTools(daemon, local)
			remoteClient, _ := newScriptedRemoteHub(t, func(method string, _ json.RawMessage) any {
				switch method {
				case appwire.MethodInitialize:
					return appwire.InitializeResponse{ProtocolVersion: appwire.ProtocolVersion, SourceID: "local", Features: appwire.FeatureSet{SessionTools: supported}}
				case appwire.MethodThreadRead:
					return appwire.ThreadReadResponse{Thread: appwire.Thread{ID: "target", SessionID: "target", Evener: appwire.EvenerThread{Ref: "local:target", InstanceID: "target"}}, TargetSessionToolsSupported: new(supported)}
				default:
					return appwire.EmptyResponse{}
				}
			})
			remote := appsource.NewRemoteHubSource("remote", nil, func(context.Context, string) (*appwire.Client, error) { return remoteClient, nil })
			sources := appsource.NewRegistry()
			sources.Add(local)
			sources.Add(remote)
			cfg := testWebConfig(t, hubcore.WebConfig{HubID: "hub-test"})
			server := newHubAppServer(cfg, sources)
			defer server.Shutdown(ctx)
			owner := &sessionOperations{cfg: cfg, sources: sources, server: server}
			bound := &boundSessionOperations{owner: owner, local: local, binding: appwire.SessionBinding{Ref: managerRef, InstanceID: instance, HubID: "hub-test", BindingID: "binding"}}
			updates, err := bound.Watch(ctx, appwire.SessionWatchRequest{Ref: "remote:target", Completion: true})
			if !supported {
				var wire appwire.WireError
				if !errors.As(err, &wire) || wire.Code != appwire.CodeInvalidRequest {
					t.Fatalf("Watch error = %v, want WireError code %d", err, appwire.CodeInvalidRequest)
				}
				return
			}
			if err != nil {
				t.Fatalf("supported remote completion watch: %v", err)
			}
			select {
			case initial := <-updates:
				if initial.Snapshot == nil || initial.Metadata.Ref != "remote:target" {
					t.Fatalf("initial remote snapshot = %+v", initial)
				}
			case <-ctx.Done():
				t.Fatal("supported remote completion watch did not attach")
			}
		})
	}
}

type observationTestSessionHubClient struct{}

func configureObservationTargetSessionTools(daemon *daemonserver.Server, source *appsource.LocalDaemonSource) {
	daemon.AppServer().InstallSessionTools(func(context.Context, appwire.SessionBinding, appwire.SessionHubClient) error { return nil })
	if source != nil {
		source.SetSessionTools(func(appwire.SessionBinding) (appwire.SessionHubClient, error) {
			return observationTestSessionHubClient{}, nil
		}, func() (string, error) { return "hub-test", nil })
	}
}

func (observationTestSessionHubClient) State(context.Context) (appwire.ManagerView, error) {
	return appwire.ManagerView{Manager: true}, nil
}
func (observationTestSessionHubClient) Invoke(context.Context, appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	return appwire.SessionOperationResponse{}, nil
}
func (observationTestSessionHubClient) Watch(context.Context, appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	return nil, nil
}

func TestManagerObservationClearRotatesHistoryAndEndsWatch(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	const ref, instance = "local:manager-workspace", "manager-instance"
	daemon := daemonserver.NewServer(daemonserver.ServerConfig{HubToken: "test-token", StateDir: t.TempDir()})
	defer daemon.Close()
	initialPath := filepath.Join(t.TempDir(), "initial.transcript.jsonl")
	initialWriter, err := transcript.NewWriter(initialPath, transcript.Header{SessionID: instance})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := initialWriter.Record(schema.Turn{Format: schema.TurnFormatIdentity, TurnID: "seed-turn", Kind: schema.TurnUserInput, Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "seed history"}}}}, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatal(err)
	}
	initialLength := initialWriter.RecordedLength()
	if err := initialWriter.Close(); err != nil {
		t.Fatal(err)
	}
	identity, err := daemonserver.PrepareAppIdentityForRef("local", instance, ref, initialPath)
	if err != nil {
		t.Fatal(err)
	}
	daemon.ReplaceAppIdentity(identity.WithBootGeneration("7@manager").WithRecordedLength(initialLength), nil)
	upstream := httptest.NewServer(http.HandlerFunc(daemon.AppServer().ServeWebSocket))
	defer upstream.Close()
	entry := rendezvous.Entry{Protocol: appwire.ProtocolVersion, Endpoint: upstream.URL, SourceID: "local", ThreadID: instance, SessionID: instance, WorkspaceRef: ref, InstanceID: instance, HubToken: "test-token"}
	// The listing closure runs on several goroutines at once (a relay read
	// and the watch's state read both list entries), and the clear handler
	// below swaps the instance from its own goroutine, so the current
	// instance is atomic and the entry template is copied, never mutated:
	// sharing a mutated capture is a data race the detector caught in CI.
	var currentInstance atomic.Value
	currentInstance.Store(instance)
	source := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
		current := currentInstance.Load().(string)
		listed := entry
		listed.InstanceID, listed.SessionID, listed.ThreadID = current, current, current
		listed = withSyntheticIdentity(listed)
		return []appsource.LocalDaemonEntry{{Entry: listed, SessionID: current, Manager: true}}
	}, upstream.Client())
	configureObservationTargetSessionTools(daemon, source)
	replacementPath := filepath.Join(t.TempDir(), "replacement.transcript.jsonl")
	replacementWriter, err := transcript.NewWriter(replacementPath, transcript.Header{SessionID: "replacement-instance"})
	if err != nil {
		t.Fatal(err)
	}
	replacementLength := replacementWriter.RecordedLength()
	if err := replacementWriter.Close(); err != nil {
		t.Fatal(err)
	}
	newIdentity, err := daemonserver.PrepareAppIdentityForRef("local", "replacement-instance", ref, replacementPath)
	if err != nil {
		t.Fatal(err)
	}
	daemon.SetClearFunc(func(context.Context, appwire.ThreadClearParams) error {
		currentInstance.Store("replacement-instance")
		daemon.ReplaceAppIdentity(newIdentity.WithBootGeneration("8@manager").WithRecordedLength(replacementLength), nil)
		return nil
	})
	sources := appsource.NewRegistry()
	sources.Add(source)
	cfg := testWebConfig(t, hubcore.WebConfig{HubID: "hub-test"})
	server := appserver.NewServer(appserver.ServerConfig{})
	defer server.Shutdown(ctx)
	owner := &sessionOperations{cfg: cfg, sources: sources, relays: newHubRelay(server, cfg, sources), server: server}
	var targetReads atomic.Int32
	appserver.HandleTyped(server.Router(), appwire.MethodThreadRead, func(ctx context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		targetReads.Add(1)
		return owner.Read(ctx, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodThreadClear, func(ctx context.Context, params appwire.ThreadClearParams) (appwire.ThreadClearResponse, error) {
		return clearThreadControl(ctx, cfg, sources, params)
	})
	hubHTTP := httptest.NewServer(http.HandlerFunc(server.ServeWebSocket))
	defer hubHTTP.Close()
	binding := &boundSessionOperations{owner: owner, local: source, binding: appwire.SessionBinding{Ref: ref, InstanceID: instance, HubID: "hub-test", BindingID: "binding"}}
	updates, err := binding.Watch(ctx, appwire.SessionWatchRequest{Ref: ref, Completion: true})
	if err != nil {
		t.Fatalf("completion watch: %v", err)
	}
	var initial appwire.SessionWatchUpdate
	select {
	case initial = <-updates:
		if initial.Snapshot == nil || initial.Snapshot.Snapshot == nil {
			t.Fatalf("initial snapshot lacks history identity: %+v", initial)
		}
	case <-ctx.Done():
		t.Fatal("initial observation blocked")
	}
	clearClient := dialHubRPC(t, hubHTTP)
	defer clearClient.Close()
	if _, err := clearClient.Initialize(ctx, appwire.InitializeParams{}); err != nil {
		t.Fatal(err)
	}
	cleared, err := clearClient.ThreadClear(ctx, appwire.ThreadClearParams{Ref: ref, ClientMutationID: "clear-observation-target", ExpectedInstanceID: instance})
	if err != nil {
		t.Fatalf("clear target: %v", err)
	}
	if cleared.Thread.Evener.InstanceID != "replacement-instance" {
		t.Fatalf("clear returned instance %q, want replacement-instance", cleared.Thread.Evener.InstanceID)
	}
	replacementRead, err := clearClient.ThreadRead(ctx, appwire.ThreadReadParams{Ref: ref, IncludeTurns: true})
	if err != nil {
		t.Fatalf("read replacement history: %v", err)
	}
	if replacementRead.Snapshot == nil || replacementRead.Snapshot.Incarnation == initial.Snapshot.Snapshot.Incarnation || replacementRead.Epoch == initial.Snapshot.Epoch {
		t.Fatalf("clear did not rotate history identity: before=%+v after=%+v", initial.Snapshot, replacementRead)
	}
	select {
	case got, open := <-updates:
		if open && (got.Snapshot == nil || got.Metadata.InstanceID != cleared.Thread.Evener.InstanceID) {
			t.Fatalf("clear delivered non-replacement update %+v", got)
		}
		if open {
			select {
			case _, stillOpen := <-updates:
				if stillOpen {
					t.Fatal("replacement watch remained open")
				}
			case <-ctx.Done():
				t.Fatal("replacement watch did not close")
			}
		}
	case <-ctx.Done():
		t.Fatal("watch did not end after clear")
	}
	if targetReads.Load() != 2 {
		t.Fatalf("hub reads=%d, want initial watch read and independent replacement read only", targetReads.Load())
	}
}

func TestManagerObservationStartupWindowDoesNotCancelBinding(t *testing.T) {
	// A communicate watch whose initial window holds more recorded
	// observations than the reverse transport's 32-update queue must deliver
	// them through the snapshot alone. Replaying each window observation as
	// an individual frame floods the queue while the consumer is still
	// taking the snapshot, and the overflow path cancels the whole binding:
	// every other watch and in-flight Manager operation dies with it on an
	// otherwise healthy connection.
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	const ref, instance = "local:manager-workspace", "manager-instance"
	const observations = 40
	path := filepath.Join(t.TempDir(), "observed.transcript.jsonl")
	w, err := transcript.NewWriter(path, transcript.Header{SessionID: instance})
	if err != nil {
		t.Fatal(err)
	}
	for i := range observations {
		callID := fmt.Sprintf("startup-call-%d", i)
		entries := []schema.Turn{
			{Format: schema.TurnFormatIdentity, TurnID: fmt.Sprintf("startup-turn-%d", i), TurnKind: schema.TurnSpanExecution, Kind: schema.TurnAssistant,
				Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
					{Kind: llm.ContentText, Text: "startup-sentinel"},
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: callID, Name: "communicate", Arguments: []byte(`{"message":"startup-sentinel"}`)}},
				}}},
			{Format: schema.TurnFormatIdentity, TurnID: fmt.Sprintf("startup-turn-%d", i), Kind: schema.TurnCommunicate, CausalKnown: true,
				Communicate: &schema.CommunicateInfo{CallID: callID, Message: "startup-sentinel", EndTurn: true, EndReason: "done"}},
			{Format: schema.TurnFormatIdentity, TurnID: fmt.Sprintf("startup-turn-%d", i), Kind: schema.TurnToolResults,
				Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{Kind: llm.ContentToolResult,
					ToolResult: &llm.ToolResultData{ToolCallID: callID, Name: "communicate", Content: `{"accepted":true,"end_turn":true}`}}}}},
		}
		for _, entry := range entries {
			if _, err := w.Record(entry, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
				t.Fatal(err)
			}
		}
	}
	length := w.RecordedLength()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	type boundConnection struct {
		life    context.Context
		client  appwire.SessionHubClient
		binding appwire.SessionBinding
	}
	bound := make(chan boundConnection, 8)
	daemon := daemonserver.NewServer(daemonserver.ServerConfig{HubToken: "test-token", StateDir: t.TempDir()})
	defer daemon.Close()
	identity, err := daemonserver.PrepareAppIdentityForRef("local", instance, ref, path)
	if err != nil {
		t.Fatal(err)
	}
	daemon.ReplaceAppIdentity(identity.WithBootGeneration("7@manager").WithRecordedLength(length), nil)
	daemon.AppServer().InstallSessionTools(func(life context.Context, binding appwire.SessionBinding, client appwire.SessionHubClient) error {
		bound <- boundConnection{life: life, client: client, binding: binding}
		return nil
	})
	upstream := httptest.NewServer(http.HandlerFunc(daemon.AppServer().ServeWebSocket))
	defer upstream.Close()
	entry := withSyntheticIdentity(rendezvous.Entry{Protocol: appwire.ProtocolVersion, Endpoint: upstream.URL, SourceID: "local", ThreadID: instance, SessionID: instance, WorkspaceRef: ref, InstanceID: instance, HubToken: "test-token"})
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
	var workers sync.WaitGroup
	defer workers.Wait()
	// stop is deferred after workers.Wait so cancel runs first: the
	// reconciler workers exit only once life is canceled, and defers run
	// last-registered-first.
	life, stop := context.WithCancel(ctx)
	defer stop()
	startSessionTools(life, sources, func(f func()) { workers.Go(f) })
	select {
	case first := <-bound:
		if first.binding.Ref != ref || first.binding.InstanceID != instance {
			t.Fatalf("discovered binding=%+v", first.binding)
		}
		watchCtx, cancelWatch := context.WithCancel(ctx)
		defer cancelWatch()
		updates, err := first.client.Watch(watchCtx, appwire.SessionWatchRequest{Ref: ref, Completion: true})
		if err != nil {
			t.Fatalf("completion watch through reverse transport: %v", err)
		}
		var initial appwire.SessionWatchUpdate
		select {
		case initial = <-updates:
			if initial.Snapshot == nil {
				t.Fatalf("missing initial snapshot: %+v", initial)
			}
		case <-ctx.Done():
			t.Fatal("initial observation blocked")
		}
		windowed := 0
		for _, turn := range initial.Snapshot.Thread.Turns {
			for _, item := range turn.Items {
				if item.Observation != nil {
					windowed++
				}
			}
		}
		if windowed <= 32 {
			t.Fatalf("snapshot observations=%d, want more than the transport's 32-frame queue", windowed)
		}
		// TRIPWIRE-style quiescence bound: startup must deliver the window
		// through the snapshot alone, so nothing else may arrive here; only
		// a frame-flooding replay (the regression this test guards against)
		// or the binding's cancellation reaches the bound.
		select {
		case got, open := <-updates:
			if !open {
				t.Fatal("binding canceled at startup: individual replay frames overflowed the reverse transport's update queue")
			}
			t.Fatalf("unexpected individual replay frame after the snapshot: %+v", got)
		case <-time.After(1500 * time.Millisecond):
		}
		view, err := first.client.State(ctx)
		if err != nil {
			t.Fatalf("binding unhealthy after startup: %v", err)
		}
		if !view.Manager {
			t.Fatalf("binding lost Manager state: %+v", view)
		}
	case <-ctx.Done():
		t.Fatal("automatic binding did not arrive")
	}
}

func TestObservationSnapshotDispositionPrioritizesReplacement(t *testing.T) {
	initial := appwire.SessionObservationMetadata{Ref: "local:target", InstanceID: "old", GenerationID: "1"}
	held := appwire.ThreadReadResponse{Epoch: 3, Snapshot: &appwire.SnapshotIdentity{Incarnation: "old-history", Length: 12}}
	replacement := appwire.ThreadReadResponse{Epoch: 4, BootGeneration: "2", Snapshot: &appwire.SnapshotIdentity{Incarnation: "new-history", Length: 0}, Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: initial.Ref, InstanceID: "new"}}}
	if got := observationSnapshotDisposition(initial, held, replacement); got != observationReplaced {
		t.Fatalf("replacement disposition=%v, want observationReplaced despite rotated history", got)
	}
	rotatedHistory := replacement
	rotatedHistory.Thread.Evener.InstanceID = initial.InstanceID
	rotatedHistory.BootGeneration = initial.GenerationID
	if got := observationSnapshotDisposition(initial, held, rotatedHistory); got != observationReanchors {
		t.Fatalf("same-target history discontinuity disposition=%v, want observationReanchors", got)
	}
	continues := appwire.ThreadReadResponse{Epoch: held.Epoch, Snapshot: &appwire.SnapshotIdentity{Incarnation: held.Snapshot.Incarnation, Length: held.Snapshot.Length + 1}, Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: initial.Ref, InstanceID: initial.InstanceID}}, BootGeneration: initial.GenerationID}
	if got := observationSnapshotDisposition(initial, held, continues); got != observationContinues {
		t.Fatalf("continuing history disposition=%v, want observationContinues", got)
	}
}

func managerEchoObservationItem(t *testing.T, callID, reason string, accepted bool) appwire.ThreadItem {
	t.Helper()
	path := filepath.Join(t.TempDir(), "echo.transcript.jsonl")
	w, err := transcript.NewWriter(path, transcript.Header{SessionID: "echo-session"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	result := `{"accepted":false,"end_turn":true}`
	if accepted {
		result = `{"accepted":true,"end_turn":true}`
	}
	entries := []schema.Turn{
		{Format: schema.TurnFormatIdentity, TurnID: "echo-turn", TurnKind: schema.TurnSpanExecution, Kind: schema.TurnAssistant,
			Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
				{Kind: llm.ContentText, Text: "echo-sentinel"},
				{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: callID, Name: "communicate", Arguments: []byte(`{"message":"echo-sentinel"}`)}},
			}}},
		{Format: schema.TurnFormatIdentity, TurnID: "echo-turn", Kind: schema.TurnCommunicate, CausalKnown: true,
			Communicate: &schema.CommunicateInfo{CallID: callID, Message: "echo-sentinel", EndTurn: true, EndReason: reason}},
		{Format: schema.TurnFormatIdentity, TurnID: "echo-turn", Kind: schema.TurnToolResults,
			Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{Kind: llm.ContentToolResult,
				ToolResult: &llm.ToolResultData{ToolCallID: callID, Name: "communicate", Content: result}}}}},
	}
	for _, entry := range entries {
		if _, err := w.Record(entry, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	x, err := transcriptindex.Open(path, filepath.Join(t.TempDir(), "index"))
	if err != nil {
		t.Fatal(err)
	}
	defer x.Close()
	window, err := x.Latest(20)
	if err != nil {
		t.Fatal(err)
	}
	if len(window.Candidates) != 1 || window.Candidates[0].Item.Observation == nil {
		t.Fatalf("echo projection lost evidence or duplicated display: %+v", window)
	}
	return window.Candidates[0].Item
}

func TestManagerWatchRebindCancellationAndHubRestart(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	const ref, instance = "local:manager-workspace", "manager-instance"
	daemon := daemonserver.NewServer(daemonserver.ServerConfig{HubToken: "test-token"})
	defer daemon.Close()
	identity, err := daemonserver.PrepareAppIdentityForRef("local", instance, ref, "")
	if err != nil {
		t.Fatal(err)
	}
	daemon.ReplaceAppIdentity(identity.WithBootGeneration("7@manager"), nil)
	upstream := httptest.NewServer(http.HandlerFunc(daemon.AppServer().ServeWebSocket))
	defer upstream.Close()
	entry := withSyntheticIdentity(rendezvous.Entry{Protocol: appwire.ProtocolVersion, Endpoint: upstream.URL, SourceID: "local", ThreadID: instance, SessionID: instance, WorkspaceRef: ref, InstanceID: instance, HubToken: "test-token"})
	source := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
		return []appsource.LocalDaemonEntry{{Entry: entry, SessionID: instance, Manager: true}}
	}, upstream.Client())
	sources := appsource.NewRegistry()
	sources.Add(source)
	cfg := testWebConfig(t, hubcore.WebConfig{HubID: "hub-test"})
	server := appserver.NewServer(appserver.ServerConfig{})
	owner := &sessionOperations{cfg: cfg, sources: sources, relays: newHubRelay(server, cfg, sources), server: server}
	appserver.HandleTyped(server.Router(), appwire.MethodThreadRead, owner.Read)
	binding := &boundSessionOperations{owner: owner, local: source, binding: appwire.SessionBinding{Ref: ref, InstanceID: instance, HubID: "hub-test", BindingID: "binding"}}
	readFirst := func(updates <-chan appwire.SessionWatchUpdate) appwire.SessionWatchUpdate {
		t.Helper()
		select {
		case update, open := <-updates:
			if !open || update.Snapshot == nil || update.Metadata.Ref != ref {
				t.Fatalf("watch initial cut: update=%+v open=%t", update, open)
			}
			return update
		case <-ctx.Done():
			t.Fatal("initial cut never arrived")
			return appwire.SessionWatchUpdate{}
		}
	}
	awaitClosed := func(updates <-chan appwire.SessionWatchUpdate) {
		t.Helper()
		select {
		case update, open := <-updates:
			if open {
				t.Fatalf("cancelled observation delivered %+v", update)
			}
		case <-ctx.Done():
			t.Fatal("observation not closed")
		}
	}
	request := appwire.SessionWatchRequest{Ref: ref, Events: []string{"status"}}
	firstCtx, cancelFirst := context.WithCancel(ctx)
	defer cancelFirst()
	updates, err := binding.Watch(firstCtx, request)
	if err != nil {
		t.Fatal(err)
	}
	first := readFirst(updates)
	cancelFirst()
	awaitClosed(updates)
	secondCtx, cancelSecond := context.WithCancel(ctx)
	defer cancelSecond()
	rebound, err := binding.Watch(secondCtx, request)
	if err != nil {
		t.Fatalf("rebound observation: %v", err)
	}
	second := readFirst(rebound)
	if first.Metadata.InstanceID != second.Metadata.InstanceID || first.Metadata.GenerationID != second.Metadata.GenerationID {
		t.Fatalf("same-generation rebound switched target: first=%+v second=%+v", first.Metadata, second.Metadata)
	}
	// The rebind's old upstream subscription is not gone the instant the watch
	// channel closes, so sampling the count here raced the teardown and failed
	// under load. Wait for the count to settle. This is a liveness check that the
	// rebind leaves the daemon at one subscription; it cannot be a leak check,
	// because an unsettled count and a settled one are the same reading here. The
	// leak check is the end-state assertion after the last cancel.
	testwait.UntilSeen(t, "the rebound to leave one upstream subscription",
		func() (bool, string) {
			n := daemon.AppServer().SubscriberCount(ref)
			return n == 1, fmt.Sprintf("%d upstream subscriptions", n)
		})
	// A new hub owner opens its own subscription after the old one closes.
	cancelSecond()
	awaitClosed(rebound)
	restarted := &sessionOperations{cfg: cfg, sources: sources, relays: newHubRelay(server, cfg, sources), server: server}
	appserver.HandleTyped(server.Router(), appwire.MethodThreadRead, restarted.Read)
	restartedBinding := &boundSessionOperations{owner: restarted, local: source, binding: binding.binding}
	thirdCtx, cancelThird := context.WithCancel(ctx)
	defer cancelThird()
	restored, err := restartedBinding.Watch(thirdCtx, request)
	if err != nil {
		t.Fatalf("hub restart observation: %v", err)
	}
	third := readFirst(restored)
	if third.Metadata.InstanceID != first.Metadata.InstanceID {
		t.Fatalf("hub restart switched target: %+v", third.Metadata)
	}
	cancelThird()
	awaitClosed(restored)
	// Every watch is cancelled now, so the daemon should hold no live interest
	// in the thread. This is the leak check the sampled count above cannot be:
	// a rebind that never releases its subscription leaves this stuck above
	// zero, whatever the count did while a rebind was in flight.
	testwait.UntilSeen(t, "every upstream subscription to close once all watches are cancelled",
		func() (bool, string) {
			n := daemon.AppServer().SubscriberCount(ref)
			return n == 0, fmt.Sprintf("%d upstream subscriptions", n)
		})
}

type bareReplyObservationAdapter struct{}

func (bareReplyObservationAdapter) Name() string { return "openai" }
func (bareReplyObservationAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}
func (bareReplyObservationAdapter) Complete(context.Context, llm.Request) (llm.Response, error) {
	return llm.Response{Message: llm.Assistant("Server up"), Finish: llm.FinishReason{Reason: llm.FinishReasonStop}}, nil
}

func TestManagerSessionWatchPublishesAcceptedBareText(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	const ref = "local:root-worker"
	stateDir, workDir := t.TempDir(), t.TempDir()
	client := llm.NewClient()
	client.Register(bareReplyObservationAdapter{})
	sess, err := agent.NewSession(client, provider.NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(workDir), agent.SessionConfig{
		StateDir: stateDir, Sandbox: "off", Manager: true, AgentsDocPath: filepath.Join(workDir, "absent-AGENTS.md"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	instance := sess.ID()
	daemon := daemonserver.NewServer(daemonserver.ServerConfig{HubToken: "test-token", StateDir: stateDir})
	defer daemon.Close()
	daemon.WireTranscriptHistory(sess)
	identity, err := daemonserver.PrepareAppIdentityForRef("local", instance, ref, sess.TranscriptPath())
	if err != nil {
		t.Fatal(err)
	}
	daemon.ReplaceAppIdentity(identity.WithBootGeneration("7@worker").WithRecordedLength(sess.TranscriptRecordedLength()), nil)
	upstream := httptest.NewServer(http.HandlerFunc(daemon.AppServer().ServeWebSocket))
	defer upstream.Close()
	entry := rendezvous.Entry{Protocol: appwire.ProtocolVersion, Endpoint: upstream.URL, SourceID: "local", ThreadID: instance, SessionID: instance, WorkspaceRef: ref, InstanceID: instance, HubToken: "test-token"}
	source := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
		return []appsource.LocalDaemonEntry{{Entry: entry, SessionID: instance, Manager: true}}
	}, upstream.Client())
	configureObservationTargetSessionTools(daemon, source)
	sources := appsource.NewRegistry()
	sources.Add(source)
	cfg := testWebConfig(t, hubcore.WebConfig{HubID: "hub-test"})
	server := appserver.NewServer(appserver.ServerConfig{})
	defer server.Shutdown(ctx)
	owner := &sessionOperations{cfg: cfg, sources: sources, relays: newHubRelay(server, cfg, sources), server: server}
	appserver.HandleTyped(server.Router(), appwire.MethodThreadRead, owner.Read)
	binding := &boundSessionOperations{owner: owner, local: source, binding: appwire.SessionBinding{Ref: ref, InstanceID: instance, HubID: "hub-test", BindingID: "binding"}}
	updates, err := binding.Watch(ctx, appwire.SessionWatchRequest{Ref: ref, Completion: true})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case initial, open := <-updates:
		if !open || initial.Snapshot == nil || initial.Metadata.InstanceID != instance {
			t.Fatalf("initial=%+v open=%t", initial, open)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if reply, err := sess.ProcessInput(ctx, "Is the server up?", nil); err != nil || reply != "Server up" {
		t.Fatalf("reply=%q error=%v", reply, err)
	}
	for {
		select {
		case update, open := <-updates:
			if !open {
				t.Fatal("watch closed before publishing the final reply")
			}
			if update.Event != "communicate" {
				continue
			}
			meta := update.Metadata
			if update.Snapshot != nil || meta.InstanceID != instance || meta.TurnID == "" || !meta.EndTurn || meta.EndReason != "done" || meta.TerminalAccepted == nil || !*meta.TerminalAccepted {
				t.Fatalf("live reply observation=%+v", update)
			}
			return
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}
