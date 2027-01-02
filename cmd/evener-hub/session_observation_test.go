package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/apptranscript"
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
	stack := newObservationDaemonStack(t, observationDaemonStackConfig{
		daemonConfig:   daemonserver.ServerConfig{HubToken: "test-token"},
		ref:            ref,
		instance:       instance,
		bootGeneration: "7@manager",
	})
	daemon, source, sources, cfg := stack.daemon, stack.source, stack.sources, stack.cfg
	configureObservationTargetSessionTools(daemon, source)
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
			stack := newObservationDaemonStack(t, observationDaemonStackConfig{
				daemonConfig:   daemonserver.ServerConfig{HubToken: "test-token"},
				ref:            managerRef,
				instance:       instance,
				bootGeneration: "7@manager",
			})
			local := stack.source
			configureObservationTargetSessionTools(stack.daemon, local)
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
			sources := stack.sources
			sources.Add(remote)
			cfg := stack.cfg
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
	// The listing closure runs on several goroutines at once (a relay read
	// and the watch's state read both list entries), and the clear handler
	// below swaps the instance from its own goroutine, so the current
	// instance is atomic and the entry template is copied, never mutated:
	// sharing a mutated capture is a data race the detector caught in CI.
	var currentInstance atomic.Value
	currentInstance.Store(instance)
	stack := newObservationDaemonStack(t, observationDaemonStackConfig{
		daemonConfig:   daemonserver.ServerConfig{HubToken: "test-token", StateDir: t.TempDir()},
		ref:            ref,
		instance:       instance,
		transcriptPath: initialPath,
		bootGeneration: "7@manager",
		recordedLength: initialLength,
		entries: func(entry rendezvous.Entry) []appsource.LocalDaemonEntry {
			current := currentInstance.Load().(string)
			listed := entry
			listed.InstanceID, listed.SessionID, listed.ThreadID = current, current, current
			return []appsource.LocalDaemonEntry{{Entry: listed, SessionID: current, Manager: true}}
		},
	})
	daemon, source, sources, cfg := stack.daemon, stack.source, stack.sources, stack.cfg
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
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: callID, Name: "communicate", Arguments: []byte(`{"content":"startup-sentinel"}`)}},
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
	entry := rendezvous.Entry{Protocol: appwire.ProtocolVersion, Endpoint: upstream.URL, SourceID: "local", ThreadID: instance, SessionID: instance, WorkspaceRef: ref, InstanceID: instance, HubToken: "test-token"}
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
				{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: callID, Name: "communicate", Arguments: []byte(`{"content":"echo-sentinel"}`)}},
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
	stack := newObservationDaemonStack(t, observationDaemonStackConfig{
		daemonConfig:   daemonserver.ServerConfig{HubToken: "test-token"},
		ref:            ref,
		instance:       instance,
		bootGeneration: "7@manager",
	})
	daemon, source, sources, cfg := stack.daemon, stack.source, stack.sources, stack.cfg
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
	stack := newObservationDaemonStack(t, observationDaemonStackConfig{
		daemonConfig:   daemonserver.ServerConfig{HubToken: "test-token", StateDir: stateDir},
		ref:            ref,
		instance:       instance,
		transcriptPath: sess.TranscriptPath(),
		bootGeneration: "7@worker",
		recordedLength: sess.TranscriptRecordedLength(),
		beforeIdentity: func(daemon *daemonserver.Server) {
			daemon.WireTranscriptHistory(sess)
		},
	})
	daemon, source, sources, cfg := stack.daemon, stack.source, stack.sources, stack.cfg
	configureObservationTargetSessionTools(daemon, source)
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

func TestManagerWatchAdmissionRequiresTargetSessionTools(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		request    appwire.SessionWatchRequest
		wantRefuse bool
		upgraded   bool
	}{
		{name: "old target completion", request: appwire.SessionWatchRequest{Ref: "local:target", Completion: true}, wantRefuse: true},
		{name: "old target communicate", request: appwire.SessionWatchRequest{Ref: "local:target", Events: []string{"communicate"}}, wantRefuse: true},
		{name: "old target mixed", request: appwire.SessionWatchRequest{Ref: "local:target", Events: []string{"status", "communicate"}}, wantRefuse: true},
		{name: "old target status", request: appwire.SessionWatchRequest{Ref: "local:target", Events: []string{"status"}}},
		{name: "upgraded target empty history", request: appwire.SessionWatchRequest{Ref: "local:target", Completion: true}, upgraded: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			const managerRef, targetRef = "local:manager", "local:target"
			peer := newObservationAdmissionPeer(t, tc.upgraded)
			entries := []appsource.LocalDaemonEntry{
				{Entry: rendezvous.Entry{Protocol: appwire.ProtocolVersion, SourceID: "local", ThreadID: "manager", SessionID: "manager", WorkspaceRef: managerRef}, SessionID: "manager", Manager: true},
				{Entry: rendezvous.Entry{Protocol: appwire.ProtocolVersion, Endpoint: peer.URL, SourceID: "local", ThreadID: "target", SessionID: "target", WorkspaceRef: targetRef}, SessionID: "target"},
			}
			source := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry { return entries }, nil)
			sources := appsource.NewRegistry()
			sources.Add(source)
			cfg := testWebConfig(t, hubcore.WebConfig{})
			server := newHubAppServer(cfg, sources)
			defer server.Shutdown(ctx)
			owner := &sessionOperations{cfg: cfg, sources: sources, server: server}
			bound := &boundSessionOperations{owner: owner, local: source, binding: appwire.SessionBinding{Ref: managerRef, InstanceID: "manager", BindingID: "binding"}}
			updates, err := bound.Watch(ctx, tc.request)
			if tc.wantRefuse {
				var wire appwire.WireError
				if !errors.As(err, &wire) || wire.Code != appwire.CodeInvalidRequest {
					t.Fatalf("Watch error = %v, want WireError code %d", err, appwire.CodeInvalidRequest)
				}
				return
			}
			if err != nil {
				t.Fatalf("Watch: %v", err)
			}
			if tc.upgraded {
				select {
				case initial := <-updates:
					if initial.Snapshot == nil || len(initial.Snapshot.Thread.Turns) != 0 {
						t.Fatalf("upgraded empty-history initial snapshot = %+v", initial)
					}
				case <-ctx.Done():
					t.Fatal("empty-history completion watch did not attach")
				}
				return
			}
			select {
			case initial := <-updates:
				if initial.Snapshot == nil {
					t.Fatalf("status watch initial cut = %+v", initial)
				}
			case <-ctx.Done():
				t.Fatal("status watch did not attach")
			}
			peer.server.Broadcast("target", appwire.NotifyThreadStatusChanged, appwire.ThreadStatusChangedParams{Ref: targetRef, ThreadID: "target"})
			select {
			case update := <-updates:
				if update.Event != "status" || update.Notification == nil || update.Metadata.Ref != targetRef {
					t.Fatalf("status update = %+v", update)
				}
			case <-ctx.Done():
				t.Fatal("scripted status notification was not delivered")
			}
		})
	}
}

// observationAdmissionPeer is an external scripted v7 daemon. Old peers return
// no SessionTools feature; both versions return history items without evidence.
type observationAdmissionPeer struct {
	URL    string
	server *appserver.Server
}

func newObservationAdmissionPeer(t *testing.T, features bool) observationAdmissionPeer {
	t.Helper()
	peer := observationAdmissionPeer{server: appserver.NewServer(appserver.ServerConfig{SourceID: "local", Features: appwire.FeatureSet{SessionTools: features}})}
	appserver.HandleTyped(peer.server.Router(), appwire.MethodThreadRead, func(ctx context.Context, _ appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		if err := appserver.SubscribeWithAdmission(ctx, "target", false); err != nil {
			return appwire.ThreadReadResponse{}, err
		}
		turns := []appwire.Turn{{ID: "old-turn", ItemsView: appwire.TurnItemsViewFragment, Items: []appwire.ThreadItem{{ID: "without-observation", TranscriptKey: "old-entry", Position: &appwire.ThreadItemPosition{Entry: 1}}}}}
		if features {
			turns = nil
		}
		return appwire.ThreadReadResponse{Thread: appwire.Thread{ID: "target", SessionID: "target", Evener: appwire.EvenerThread{Ref: "local:target", InstanceID: "target"}, Turns: turns}}, nil
	})
	httpServer := httptest.NewServer(http.HandlerFunc(peer.server.ServeWebSocket))
	t.Cleanup(func() { _ = peer.server.Shutdown(t.Context()); httpServer.Close() })
	peer.URL = "ws" + strings.TrimPrefix(httpServer.URL, "http")
	return peer
}

func TestManagerRemoteWatchAdmissionUsesThreadReadTargetSupport(t *testing.T) {
	for _, tc := range []struct {
		name        string
		support     *bool
		completion  bool
		wantRefusal bool
	}{
		{name: "unsupported target", support: new(false), completion: true, wantRefusal: true},
		{name: "old hub omits target support", support: nil, completion: true, wantRefusal: true},
		{name: "supported target", support: new(true), completion: true},
		{name: "status remains available", support: new(false)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			managerRef := "local:manager"
			managerEntry := rendezvous.Entry{Protocol: appwire.ProtocolVersion, SourceID: "local", ThreadID: "manager", SessionID: "manager", WorkspaceRef: managerRef}
			local := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
				return []appsource.LocalDaemonEntry{{Entry: managerEntry, SessionID: "manager", Manager: true}}
			}, nil)
			remoteServer := appserver.NewServer(appserver.ServerConfig{ServerName: "remote-hub", SourceID: "remote", Features: appwire.FeatureSet{SessionTools: true}})
			appserver.HandleTyped(remoteServer.Router(), appwire.MethodThreadRead, func(ctx context.Context, _ appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
				if err := appserver.SubscribeWithAdmission(ctx, "target", false); err != nil {
					return appwire.ThreadReadResponse{}, err
				}
				return appwire.ThreadReadResponse{Thread: appwire.Thread{ID: "target", SessionID: "target", Evener: appwire.EvenerThread{Ref: "local:target", InstanceID: "target"}}, TargetSessionToolsSupported: tc.support}, nil
			})
			remoteTransport, err := remoteServer.NewInProcessTransport(ctx)
			if err != nil {
				t.Fatal(err)
			}
			remoteClient := appwire.NewClient(remoteTransport)
			remoteClient.Start(ctx)
			defer remoteClient.Close()
			if _, err := remoteClient.Initialize(ctx, appwire.InitializeParams{}); err != nil {
				t.Fatal(err)
			}
			remote := appsource.NewRemoteHubSource("remote", nil, func(context.Context, string) (*appwire.Client, error) { return remoteClient, nil })
			sources := appsource.NewRegistry()
			sources.Add(local)
			sources.Add(remote)
			cfg := testWebConfig(t, hubcore.WebConfig{})
			server := newHubAppServer(cfg, sources)
			defer server.Shutdown(ctx)
			owner := &sessionOperations{cfg: cfg, sources: sources, server: server}
			bound := &boundSessionOperations{owner: owner, local: local, binding: appwire.SessionBinding{Ref: managerRef, InstanceID: "manager", BindingID: "binding"}}
			updates, err := bound.Watch(ctx, appwire.SessionWatchRequest{Ref: "remote:target", Completion: tc.completion, Events: []string{"status"}})
			if tc.wantRefusal {
				var wire appwire.WireError
				if !errors.As(err, &wire) || wire.Code != appwire.CodeInvalidRequest {
					t.Fatalf("Watch error = %#v, want InvalidRequest refusal", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Watch: %v", err)
			}
			select {
			case initial := <-updates:
				if initial.Snapshot == nil {
					t.Fatalf("initial update = %+v, want snapshot", initial)
				}
			case <-ctx.Done():
				t.Fatal("remote watch did not attach")
			}
		})
	}
}

func TestHubThreadReadReportsHostingDaemonSessionTools(t *testing.T) {
	for _, tc := range []struct {
		name      string
		supported bool
	}{
		{name: "supported daemon", supported: true},
		{name: "older daemon", supported: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newHubRelayProgressFixtureWithSessionTools(t, hubcore.RelayLifecycleHooks{}, tc.supported)
			client := fixture.open()
			response, err := client.ThreadRead(fixture.ctx, appwire.ThreadReadParams{Ref: rootRef, Subscribe: true})
			if err != nil {
				t.Fatalf("ThreadRead: %v", err)
			}
			if response.TargetSessionToolsSupported == nil || *response.TargetSessionToolsSupported != tc.supported {
				t.Fatalf("target session-tools support = %v, want %t", response.TargetSessionToolsSupported, tc.supported)
			}
		})
	}
}

func TestManagerObservationAnswerIsNotCommunicate(t *testing.T) {
	t.Parallel()
	for _, kind := range []schema.TurnKind{schema.TurnUserInput, schema.TurnSteering} {
		items, _ := apptranscript.ProjectEntryParts("answer", 1, schema.Turn{Format: schema.TurnFormatIdentity, TurnID: "answer", Kind: kind, Message: llm.User("answer"), AnswerToTurnIDs: []string{"question"}}, nil, nil, nil)
		if len(items) != 1 || items[0].Observation == nil {
			t.Fatal("missing actual input observation")
		}
		updates := recordedObservationUpdates(items, appwire.SessionWatchRequest{Completion: true, Events: []string{"communicate"}}, "local:worker", "instance", "1@worker")
		if len(updates) != 0 {
			t.Fatalf("accepted input became communicate: %+v", updates)
		}
	}
}

// meteredSession answers the daemon's samples of a session whose context use
// the test moves. The samples no event of the test asks for stay unanswered.
type meteredSession struct {
	daemonserver.ThreadEnvelopeSource
	used       int
	question   *appwire.PendingQuestion
	pendingAsk *appwire.PendingAskState
}

func (s *meteredSession) ContextStatus() (daemonserver.ContextMetrics, float64) {
	return daemonserver.ContextMetrics{Used: s.used, Window: 1000}, float64(s.used) / 1000
}

func (*meteredSession) WorkMetrics() (int64, *appwire.EvenerUsage, int64) { return 0, nil, 0 }

func (*meteredSession) SessionMeta() schema.SessionMeta { return schema.SessionMeta{} }

func (s *meteredSession) PendingAskSnapshot() (*appwire.PendingQuestion, *appwire.PendingAskState) {
	state := s.pendingAsk
	if state == nil {
		state = &appwire.PendingAskState{Version: 1}
	}
	return s.question, state
}

func (*meteredSession) AwaitingAnswerState() (bool, string) { return false, "" }

// meteredWatch is a watch on a real daemon that serves a meteredSession.
type meteredWatch struct {
	daemon  *daemonserver.Server
	session *meteredSession
	// broadcast sends a frame from the hub to those who follow the session.
	broadcast func(method string, params any)
	// next answers what the watcher hears next.
	next func() appwire.SessionWatchUpdate
}

const (
	meteredWatchRef      = "local:manager-workspace"
	meteredWatchInstance = "manager-instance"
)

func watchMeteredSession(t *testing.T, session *meteredSession, selected ...string) meteredWatch {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	const ref, instance = meteredWatchRef, meteredWatchInstance
	daemon := daemonserver.NewServer(daemonserver.ServerConfig{HubToken: "test-token"})
	t.Cleanup(func() { daemon.Close() })
	identity, err := daemonserver.PrepareAppIdentityForRef("local", instance, ref, "")
	if err != nil {
		t.Fatal(err)
	}
	daemon.ReplaceAppIdentity(identity.WithBootGeneration("7@manager"), nil)
	daemon.SetThreadEnvelopeSource(session)
	daemon.RefreshPendingAsk()
	upstream := httptest.NewServer(http.HandlerFunc(daemon.AppServer().ServeWebSocket))
	t.Cleanup(upstream.Close)
	entry := rendezvous.Entry{Protocol: appwire.ProtocolVersion, Endpoint: upstream.URL, SourceID: "local", ThreadID: instance, SessionID: instance, WorkspaceRef: ref, InstanceID: instance, HubToken: "test-token"}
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
	updates, err := binding.Watch(ctx, appwire.SessionWatchRequest{Ref: ref, Events: selected})
	if err != nil {
		t.Fatal(err)
	}
	next := func() appwire.SessionWatchUpdate {
		t.Helper()
		select {
		case update, open := <-updates:
			if !open {
				t.Fatal("the watch ended")
			}
			return update
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		return appwire.SessionWatchUpdate{}
	}
	return meteredWatch{daemon: daemon, session: session, next: next, broadcast: func(method string, params any) { server.Broadcast(ref, method, params) }}
}

// nextSnapshot is the next reading the watcher gets, which must say whether a
// question waits.
func (w meteredWatch) nextSnapshot(t *testing.T, askPending bool) {
	t.Helper()
	update := w.next()
	if update.Snapshot == nil {
		t.Fatalf("update = %+v, want a snapshot", update)
	}
	if update.Snapshot.Thread.Evener.AskPending != askPending {
		t.Fatalf("the snapshot says a question waits: %t, want %t", update.Snapshot.Thread.Evener.AskPending, askPending)
	}
}

// moveFiguresAtRest compacts the session, which moves its context use to used.
func (w meteredWatch) moveFiguresAtRest(used int) {
	w.session.used = used
	daemonserver.BridgeEvent(w.daemon, events.SessionEvent{Kind: events.EventContextCompaction, SessionID: meteredWatchInstance, Data: events.ContextCompactionData{}}, nil)
}

// answerQuestion takes the question back without a status of its own.
func (w meteredWatch) answerQuestion() {
	w.session.question = nil
	revision := uint64(1)
	if w.session.pendingAsk != nil {
		revision = w.session.pendingAsk.Revision + 1
	}
	w.session.pendingAsk = &appwire.PendingAskState{Version: 1, Revision: revision}
	w.daemon.RefreshPendingAsk()
}

func (w meteredWatch) assertHears(t *testing.T, statuses ...string) {
	t.Helper()
	for _, want := range statuses {
		update := w.next()
		var status appwire.ThreadStatusChangedParams
		if update.Event != "status" || update.Notification == nil {
			t.Fatalf("update = %+v, want a status", update)
		}
		if err := json.Unmarshal(update.Notification.Params, &status); err != nil {
			t.Fatal(err)
		}
		if status.Status.Type != want {
			t.Fatalf("the watcher heard %q, want %q", status.Status.Type, want)
		}
	}
}

// A watcher of a session's status hears its transitions. The daemon's repeat of
// a resting status, which carries figures that moved with no turn running, is
// not one.
func TestStatusWatchIgnoresARestingStatusRepeatedForItsFigures(t *testing.T) {
	watch := watchMeteredSession(t, &meteredSession{used: 100}, "status")
	watch.nextSnapshot(t, false)

	watch.daemon.SetProcessingTurn("t_one")
	watch.session.used = 200
	watch.daemon.SetProcessing(false)
	watch.moveFiguresAtRest(50)
	watch.daemon.SetProcessingTurn("t_two")

	watch.assertHears(t, appwire.ThreadStatusActive, appwire.ThreadStatusIdle, appwire.ThreadStatusActive)
}

// A snapshot tells the watcher the status and the question that waits, so a
// repeat of them for the figures is no news, whether it follows the watch's
// first snapshot or one read again after a gap.
func TestWatchIgnoresARepeatOfWhatItsSnapshotSaid(t *testing.T) {
	question := &appwire.PendingQuestion{Question: "Which one?", Count: 1}

	t.Run("the first snapshot", func(t *testing.T) {
		watch := watchMeteredSession(t, &meteredSession{used: 100, question: question}, "status", "question")
		watch.nextSnapshot(t, true)

		watch.moveFiguresAtRest(50)
		watch.answerQuestion()
		watch.daemon.SetProcessingTurn("t_one")

		watch.assertHears(t, appwire.ThreadStatusActive)
	})

	t.Run("a snapshot read again", func(t *testing.T) {
		watch := watchMeteredSession(t, &meteredSession{used: 100}, "status", "question")
		watch.nextSnapshot(t, false)

		// No frame announces this question, as when the hub lost one.
		watch.session.question = question
		watch.session.pendingAsk = &appwire.PendingAskState{Version: 1, Revision: 1}
		watch.daemon.RefreshPendingAsk()
		watch.broadcast(appwire.NotifyEvenerThreadResync, appwire.ThreadResyncParams{Ref: meteredWatchRef, ThreadID: meteredWatchInstance})
		if update := watch.next(); update.Notification == nil || update.Notification.Method != appwire.NotifyEvenerThreadResync {
			t.Fatalf("update = %+v, want the resync", update)
		}
		watch.nextSnapshot(t, true)

		watch.moveFiguresAtRest(50)
		watch.answerQuestion()
		watch.daemon.SetProcessingTurn("t_one")

		watch.assertHears(t, appwire.ThreadStatusActive)
	})
}

// A live question observation must carry the same entry identity a snapshot
// reports for the same pending question. The status frame's stamped
// pendingQuestionId supplies it, so a dropped live question matches the
// snapshot that replays it on re-admission instead of counting as a new
// question.
func TestQuestionWatchLiveEntryMatchesSnapshotIdentity(t *testing.T) {
	question := &appwire.PendingQuestion{
		Question: "Which one?",
		Options:  []string{"A", "B"},
		Count:    2,
		TurnID:   "turn-ask",
		CallID:   "call-ask",
	}
	watch := watchMeteredSession(t, &meteredSession{used: 100}, "question")
	watch.nextSnapshot(t, false)

	watch.session.question = question
	watch.session.pendingAsk = &appwire.PendingAskState{Version: 1, Revision: 3}
	watch.daemon.RefreshPendingAskAndNotify()

	update := watch.next()
	if update.Event != "question" || update.Snapshot != nil || update.Notification == nil {
		t.Fatalf("update = %+v, want a live question", update)
	}
	want := appwire.QuestionObservationEntryID(appwire.EvenerThread{
		AskPending: true,
		PendingAsk: watch.session.pendingAsk,
	})
	if update.Metadata.EntryID != want {
		t.Fatalf("live question entry identity = %q, want snapshot identity %q", update.Metadata.EntryID, want)
	}
}

// The saved transcript, history index, daemon, source and shared observation
// owner are real. Only the external HTTP/WebSocket connection is held closed.
func TestManagerObservationReconnectBeyondLatestPage(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	const id, ref = "paged-worker", "local:paged-worker"
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	writer, err := transcript.NewWriter(path, transcript.Header{SessionID: id})
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	appendEntry := func(entry schema.Turn) {
		t.Helper()
		entry.Format = schema.TurnFormatIdentity
		if _, err := writer.Record(entry, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatal(err)
		}
	}
	communicate := func(turn, call string, done bool) {
		t.Helper()
		reason := ""
		if done {
			reason = "done"
		}
		appendEntry(schema.Turn{TurnID: turn, TurnKind: schema.TurnSpanExecution, Kind: schema.TurnCommunicate, CausalKnown: true, Communicate: &schema.CommunicateInfo{CallID: call, Message: call, EndTurn: done, EndReason: reason}})
		appendEntry(schema.Turn{TurnID: turn, Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: call, Name: "communicate", Content: fmt.Sprintf(`{"accepted":true,"end_turn":%t}`, done)}}}}})
	}
	communicate("A", "old-done", true)
	communicate("B", "watched-progress", false)
	daemon := daemonserver.NewServer(daemonserver.ServerConfig{})
	defer daemon.Close()
	identity, err := daemonserver.PrepareAppIdentityForRef("local", id, ref, path)
	if err != nil {
		t.Fatal(err)
	}
	daemon.ReplaceAppIdentity(identity.WithBootGeneration("7"), nil)
	var mu sync.Mutex
	var connections []net.Conn
	var gate chan struct{}
	entered := make(chan struct{}, 1)
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		wait := gate
		mu.Unlock()
		if wait != nil {
			select {
			case entered <- struct{}{}:
			default:
			}
			select {
			case <-wait:
			case <-r.Context().Done():
				return
			}
		}
		daemon.AppServer().ServeWebSocket(w, r)
	}))
	upstream.Config.ConnState = func(conn net.Conn, state http.ConnState) {
		if state == http.StateHijacked {
			mu.Lock()
			connections = append(connections, conn)
			mu.Unlock()
		}
	}
	upstream.Start()
	defer upstream.Close()
	defer func() {
		mu.Lock()
		all, wait := connections, gate
		gate = nil
		mu.Unlock()
		if wait != nil {
			close(wait)
		}
		for _, conn := range all {
			_ = conn.Close()
		}
	}()
	entry := rendezvous.Entry{Protocol: appwire.ProtocolVersion, Endpoint: upstream.URL, SourceID: "local", SessionID: id, ThreadID: id, WorkspaceRef: ref, InstanceID: id}
	source := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
		return []appsource.LocalDaemonEntry{{Entry: entry, SessionID: id}, {Entry: rendezvous.Entry{Protocol: appwire.ProtocolVersion, SourceID: "local", SessionID: "manager", InstanceID: "manager", WorkspaceRef: "local:manager"}, SessionID: "manager", Manager: true}}
	}, upstream.Client())
	configureObservationTargetSessionTools(daemon, source)
	sources := appsource.NewRegistry()
	sources.Add(source)
	cfg := testWebConfig(t, hubcore.WebConfig{})
	server := newHubAppServer(cfg, sources)
	defer server.Shutdown(ctx)
	owner := &sessionOperations{cfg: cfg, sources: sources, server: server}
	transport, err := server.NewInProcessTransport(ctx)
	if err != nil {
		t.Fatal(err)
	}
	human := appwire.NewClient(transport)
	human.Start(ctx)
	defer human.Close()
	if _, err := human.Initialize(ctx, appwire.InitializeParams{}); err != nil {
		t.Fatal(err)
	}
	if _, err := human.ThreadRead(ctx, appwire.ThreadReadParams{Ref: ref, Subscribe: true}); err != nil {
		t.Fatal(err)
	}
	bound := &boundSessionOperations{owner: owner, local: source, binding: appwire.SessionBinding{Ref: "local:manager", InstanceID: "manager", BindingID: "binding"}}
	watchCtx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()
	updates, err := bound.Watch(watchCtx, appwire.SessionWatchRequest{Ref: ref, Completion: true})
	if err != nil {
		t.Fatal(err)
	}
	initial := <-updates
	if initial.Snapshot == nil || initial.Snapshot.Snapshot == nil {
		t.Fatalf("no initial saved snapshot: %+v", initial)
	}
	// The initial snapshot alone carries the window's recorded observations:
	// old-done and watched-progress ride its turns, and no individual frames
	// follow. Closing the transport afterwards starts recovery from that
	// held snapshot.
	observed := 0
	for _, turn := range initial.Snapshot.Thread.Turns {
		for _, item := range turn.Items {
			if item.Observation != nil {
				observed++
			}
		}
	}
	if observed != 2 {
		t.Fatalf("initial snapshot observations=%d, want the two recorded communicates", observed)
	}
	select {
	case update := <-updates:
		t.Fatalf("unexpected frame after the initial snapshot: %+v", update)
	case <-time.After(500 * time.Millisecond):
	}
	mu.Lock()
	gate = make(chan struct{})
	old := connections
	connections = nil
	mu.Unlock()
	for _, conn := range old {
		_ = conn.Close()
	}
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("shared owner never attempted reconnect")
	}
	communicate("B", "watched-done", true)
	for i := range 95 {
		appendEntry(schema.Turn{TurnID: "C", TurnKind: schema.TurnSpanExecution, Kind: schema.TurnUserInput, Message: llm.User(fmt.Sprintf("later-item-%d", i))})
	}
	communicate("C", "newer-done", true)
	mu.Lock()
	release := gate
	gate = nil
	mu.Unlock()
	close(release)
	found, snapshots := 0, 0
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case update, open := <-updates:
			if !open {
				t.Fatal("observation closed during recovery")
			}
			if update.Snapshot != nil {
				snapshots++
				for _, turn := range update.Snapshot.Thread.Turns {
					for _, item := range turn.Items {
						if item.Observation != nil && item.Observation.TurnID == "B" && item.Observation.TerminalAccepted != nil && *item.Observation.TerminalAccepted && item.Observation.EndTurn {
							found++
						}
					}
				}
			}
			if update.Event == "communicate" && update.Metadata.TurnID == "B" && update.Metadata.TerminalAccepted != nil && *update.Metadata.TerminalAccepted && update.Metadata.EndTurn {
				found++
			}
			if found > 1 {
				t.Fatalf("duplicate recovered B completion: %d", found)
			}
			if found == 1 {
				goto recovered
			}
		case <-deadline.C:
			t.Fatalf("watched B completion missing beyond latest page: recovered snapshots=%d, completions=%d", snapshots, found)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
recovered:
	// Cancel only the Manager. The human keeps the canonical upstream alive.
	stopWatch()
	for range updates {
	}
	if got := daemon.AppServer().SubscriberCount(ref); got != 1 {
		t.Fatalf("human upstream subscriptions=%d, want 1", got)
	}
	daemon.RecordAppEvent(events.SessionEvent{Kind: events.EventNotesUpdated, SessionID: id, Data: events.NotesUpdatedData{HumanNote: "after-pagination-and-cancel"}})
	for {
		select {
		case n := <-human.Notifications():
			if n.Method == appwire.NotifyEvenerNotesUpdated {
				var p appwire.NotesUpdatedParams
				if err := json.Unmarshal(n.Params, &p); err != nil {
					t.Fatal(err)
				}
				if p.HumanNote == "after-pagination-and-cancel" {
					t.Logf("recovered B beyond latest snapshot, human received live note after Manager cancellation")
					return
				}
			}
		case <-ctx.Done():
			t.Fatal("human lost live subscription after Manager cancellation")
		}
	}
}

// These checks call the real daemon's indexed history through its WebSocket.
// Mutations between pages exercise the public cursor and snapshot fences, not
// a substituted ThreadTurnsList implementation.
func TestManagerObservationRecoveryPageBoundaries(t *testing.T) {
	for _, change := range []string{"append", "boot", "history", "cancel"} {
		t.Run(change, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			const id, ref = "boundary-worker", "local:boundary-worker"
			path := filepath.Join(t.TempDir(), "history.jsonl")
			writer, err := transcript.NewWriter(path, transcript.Header{SessionID: id})
			if err != nil {
				t.Fatal(err)
			}
			defer writer.Close()
			// Input fixture, not a durability test: batch the writes so seeding the
			// 225 turns does not spend the request context on one fsync per Record.
			// Close still flushes, so the transcript read back is byte-identical.
			writer.SyncInterval = time.Hour
			appendItems := func(start, count int) {
				t.Helper()
				for i := start; i < start+count; i++ {
					if _, err := writer.Record(schema.Turn{Format: schema.TurnFormatIdentity, TurnID: "work", TurnKind: schema.TurnSpanExecution, Kind: schema.TurnUserInput, Message: llm.User(fmt.Sprintf("item-%d", i))}, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
						t.Fatal(err)
					}
				}
			}
			appendItems(0, 130)
			daemon := daemonserver.NewServer(daemonserver.ServerConfig{})
			defer daemon.Close()
			identity, err := daemonserver.PrepareAppIdentityForRef("local", id, ref, path)
			if err != nil {
				t.Fatal(err)
			}
			daemon.ReplaceAppIdentity(identity.WithBootGeneration("7"), nil)
			upstream := httptest.NewServer(http.HandlerFunc(daemon.AppServer().ServeWebSocket))
			defer upstream.Close()
			client := dialHubRPC(t, upstream)
			defer client.Close()
			if _, err := client.Initialize(ctx, appwire.InitializeParams{}); err != nil {
				t.Fatal(err)
			}
			params := appwire.ThreadReadParams{Ref: ref, IncludeTurns: true, ItemLimit: appwire.TranscriptItemPageLimit}
			held, err := client.ThreadRead(ctx, params)
			if err != nil {
				t.Fatal(err)
			}
			appendItems(130, 95)
			params.HeldSnapshot = held.Snapshot
			fresh, err := client.ThreadRead(ctx, params)
			if err != nil {
				t.Fatal(err)
			}
			pages, items := 0, 0
			seen := map[string]bool{}
			err = recoverObservationHistory(ctx, client, ref, held, fresh, func(batch []appwire.ThreadItem) bool {
				pages++
				if len(batch) > appwire.TranscriptItemPageLimit {
					t.Fatalf("unbounded page: %d", len(batch))
				}
				for _, item := range batch {
					if seen[item.TranscriptKey] || item.Text == "item-225" {
						t.Fatalf("duplicate or post-cut item: %+v", item)
					}
					seen[item.TranscriptKey] = true
					items++
				}
				if pages == 1 {
					switch change {
					case "append":
						appendItems(225, 1)
					case "boot":
						// A same-ID ReplaceAppIdentity reuses its history. Move
						// away first, as Clear does, to detach that old owner.
						away, err := daemonserver.PrepareAppIdentityForRef("local", "other", "local:other", "")
						if err != nil {
							t.Fatal(err)
						}
						daemon.ReplaceAppIdentity(away, nil)
						daemon.ReplaceAppIdentity(identity.WithBootGeneration("8"), nil)
					case "history":
						replacement := filepath.Join(t.TempDir(), "replacement.jsonl")
						w, err := transcript.NewWriter(replacement, transcript.Header{SessionID: id})
						if err != nil {
							t.Fatal(err)
						}
						if err := w.Close(); err != nil {
							t.Fatal(err)
						}
						next, err := daemonserver.PrepareAppIdentityForRef("local", id, ref, replacement)
						if err != nil {
							t.Fatal(err)
						}
						away, err := daemonserver.PrepareAppIdentityForRef("local", "other", "local:other", "")
						if err != nil {
							t.Fatal(err)
						}
						daemon.ReplaceAppIdentity(away, nil)
						daemon.ReplaceAppIdentity(next.WithBootGeneration("7"), nil)
					case "cancel":
						cancel()
					}
				}
				return true
			})
			if change == "append" {
				if err != nil || pages != 3 || items != 120 {
					t.Fatalf("bounded gap recovery: pages=%d items=%d err=%v", pages, items, err)
				}
				// The held window begins at item 90. Three older pages reach it
				// without scanning the remaining older transcript to item 0.
				if !seen[held.Thread.Turns[0].Items[0].TranscriptKey] {
					t.Fatal("recovery stopped before the held window")
				}
			} else if err == nil || pages != 1 {
				t.Fatalf("changed history escaped fence: pages=%d err=%v", pages, err)
			}
		})
	}
}

func TestManagerWatchSharedDaemonReconnect(t *testing.T) {
	for _, remoteTarget := range []bool{false, true} {
		name := "local"
		if remoteTarget {
			name = "remote"
		}
		t.Run(name, func(t *testing.T) {
			f := newHubRelayProgressFixture(t, hubcore.RelayLifecycleHooks{})
			ctx := f.ctx
			sources := appsource.NewRegistry()
			target := rootRef
			if remoteTarget {
				remoteClient := f.open()
				sources.Add(appsource.NewRemoteHubSource("remote", nil, func(context.Context, string) (*appwire.Client, error) { return remoteClient, nil }))
				target = "remote:" + rootID
			} else {
				sources.Add(f.source)
			}
			local := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
				return []appsource.LocalDaemonEntry{{Entry: rendezvous.Entry{Protocol: appwire.ProtocolVersion, SourceID: "local", SessionID: "manager", InstanceID: "manager", WorkspaceRef: "local:manager"}, SessionID: "manager", Manager: true}}
			}, nil)
			cfg := testWebConfig(t, hubcore.WebConfig{})
			server := newHubAppServer(cfg, sources)
			defer server.Shutdown(ctx)
			owner := &sessionOperations{cfg: cfg, sources: sources, server: server}
			humanTransport, err := server.NewInProcessTransport(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer humanTransport.Close()
			human := appwire.NewClient(humanTransport)
			human.Start(ctx)
			if _, err := human.Initialize(ctx, appwire.InitializeParams{}); err != nil {
				t.Fatal(err)
			}
			if _, err := human.ThreadRead(ctx, appwire.ThreadReadParams{Ref: target, Subscribe: true}); err != nil {
				t.Fatal(err)
			}
			bound := &boundSessionOperations{owner: owner, local: local, binding: appwire.SessionBinding{Ref: "local:manager", InstanceID: "manager", BindingID: "binding"}}
			updates, err := bound.Watch(ctx, appwire.SessionWatchRequest{Ref: target, Completion: true})
			if err != nil {
				t.Fatal(err)
			}
			var initial appwire.SessionWatchUpdate
			select {
			case initial = <-updates:
				if initial.Snapshot == nil {
					t.Fatal("missing initial cut")
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			// Close real hijacked daemon connections without stopping the server or
			// its canonical relay owners. No Manager-side reconnect scheduler exists.
			f.closeUpstream()
			interrupted := false
			for {
				select {
				case u, ok := <-updates:
					if !ok {
						t.Fatal("watch ended instead of recovering the shared daemon connection")
					}
					if u.Notification != nil && u.Notification.Method == appwire.NotifyEvenerThreadResync {
						interrupted = true
					}
					if u.Snapshot != nil {
						if !interrupted || !reflect.DeepEqual(u.Metadata, initial.Metadata) {
							t.Fatalf("recovery cut=%+v initial=%+v interrupted=%t", u.Metadata, initial.Metadata, interrupted)
						}
						goto recovered
					}
				case <-ctx.Done():
					t.Fatal("shared reconnect did not recover Manager snapshot")
				}
			}
		recovered:
			f.daemon.RecordAppEvent(events.SessionEvent{Kind: events.EventNotesUpdated, SessionID: rootID, Data: events.NotesUpdatedData{HumanNote: "after-manager-reconnect"}})
			for {
				select {
				case n := <-human.Notifications():
					if n.Method == appwire.NotifyEvenerNotesUpdated {
						var params appwire.NotesUpdatedParams
						if err := json.Unmarshal(n.Params, &params); err != nil {
							t.Fatal(err)
						}
						if params.HumanNote == "after-manager-reconnect" {
							return
						}
					}
				case <-ctx.Done():
					t.Fatal("human lost shared subscription after daemon reconnect")
				}
			}
		})
	}
}

func TestManagerWatchResyncReReadsWithoutStatusSelector(t *testing.T) {
	for _, remoteTarget := range []bool{false, true} {
		name := "local"
		if remoteTarget {
			name = "remote"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			pool := &aliasRelayPool{}
			targetSource := &aliasRelaySource{pool: pool}
			sources := appsource.NewRegistry()
			ref := "local:target"
			cfg := testWebConfig(t, hubcore.WebConfig{})
			if remoteTarget {
				remoteSources := appsource.NewRegistry()
				remoteSources.Add(targetSource)
				// The remote peer is a current hub, so it carries a hub identity
				// and advertises session tools over Initialize.
				remoteServer := newHubAppServer(testWebConfig(t, hubcore.WebConfig{HubID: "hub-test"}), remoteSources)
				defer remoteServer.Shutdown(ctx)
				remoteHTTP := httptest.NewServer(http.HandlerFunc(remoteServer.ServeWebSocket))
				defer remoteHTTP.Close()
				client := dialHubRPC(t, remoteHTTP)
				defer client.Close()
				if _, err := client.Initialize(ctx, appwire.InitializeParams{}); err != nil {
					t.Fatal(err)
				}
				sources.Add(appsource.NewRemoteHubSource("remote", nil, func(context.Context, string) (*appwire.Client, error) { return client, nil }))
				ref = "remote:target"
			} else {
				sources.Add(targetSource)
			}
			var stateReads atomic.Int32
			local := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
				stateReads.Add(1)
				return []appsource.LocalDaemonEntry{{Entry: rendezvous.Entry{Protocol: appwire.ProtocolVersion, SourceID: "local", SessionID: "manager", InstanceID: "manager", WorkspaceRef: "local:manager"}, SessionID: "manager", Manager: true}}
			}, nil)
			server := appserver.NewServer(appserver.ServerConfig{})
			defer server.Shutdown(ctx)
			owner := &sessionOperations{cfg: cfg, sources: sources, server: server, relays: newHubRelay(server, cfg, sources)}
			var reads atomic.Int32
			readStarted, releaseRead := make(chan struct{}), make(chan struct{})
			appserver.HandleTyped(server.Router(), appwire.MethodThreadRead, func(ctx context.Context, p appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
				read, err := owner.Read(ctx, p)
				if err != nil {
					return read, err
				}
				read.Thread.Evener.InstanceID, read.BootGeneration = "instance", "1"
				if p.IncludeTurns {
					n := reads.Add(1)
					if n == 2 {
						close(readStarted)
						select {
						case <-releaseRead:
						case <-ctx.Done():
							return read, ctx.Err()
						}
						accepted := true
						read.Thread.Turns = []appwire.Turn{{ID: "watched-turn", Items: []appwire.ThreadItem{{ID: "disconnected-done", Observation: &appwire.SessionObservationMetadata{TurnID: "watched-turn", EntryID: "disconnected-done", EndTurn: true, EndReason: "done", TerminalAccepted: &accepted, CausalKnown: true}}}}}
					}
					if n >= 3 {
						read.BootGeneration = "2"
					}
				}
				return read, nil
			})
			humanTransport, err := server.NewInProcessTransport(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer humanTransport.Close()
			human := appwire.NewClient(humanTransport)
			human.Start(ctx)
			if _, err := human.Initialize(ctx, appwire.InitializeParams{}); err != nil {
				t.Fatal(err)
			}
			if _, err := human.ThreadRead(ctx, appwire.ThreadReadParams{Ref: ref, Subscribe: true}); err != nil {
				t.Fatal(err)
			}
			bound := &boundSessionOperations{owner: owner, local: local, binding: appwire.SessionBinding{Ref: "local:manager", InstanceID: "manager", BindingID: "binding"}}
			updates, err := bound.Watch(ctx, appwire.SessionWatchRequest{Ref: ref, Completion: true})
			if err != nil {
				t.Fatal(err)
			}
			select {
			case u := <-updates:
				if u.Snapshot == nil {
					t.Fatal("missing first cut")
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			emitResync := func() {
				raw, err := json.Marshal(appwire.ThreadResyncParams{Ref: "local:target", ThreadID: "target"})
				if err != nil {
					t.Fatal(err)
				}
				pool.emit(t, appwire.Notification{Method: appwire.NotifyEvenerThreadResync, Params: raw})
			}
			emitResync()
			select {
			case <-readStarted:
			case <-ctx.Done():
				t.Fatal("completion-only resync did not re-read")
			}
			beforeDrain := stateReads.Load()
			server.BroadcastAll("test/drain-during-resync", struct{}{})
			awaitActivityRelayCondition(ctx, t, func() bool { return stateReads.Load() > beforeDrain }, "watch stopped draining while the resync response was blocked")
			// A notification is queued while the snapshot response is held. The
			// existing subscription handoff must release it after the new snapshot.
			server.Broadcast(ref, appwire.NotifyThreadStatusChanged, appwire.ThreadStatusChangedParams{Ref: ref, ThreadID: "target"})
			close(releaseRead)
			awaitSnapshot := func(generation string) appwire.SessionWatchUpdate {
				t.Helper()
				for {
					select {
					case u, ok := <-updates:
						if !ok {
							t.Fatal("watch closed before authoritative cut")
						}
						if u.Snapshot != nil {
							if u.Metadata.GenerationID != generation {
								t.Fatalf("generation=%s want=%s", u.Metadata.GenerationID, generation)
							}
							return u
						}
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					}
				}
			}
			cut := awaitSnapshot("1")
			if len(cut.Snapshot.Thread.Turns) != 1 || cut.Snapshot.Thread.Turns[0].Items[0].Observation.TerminalAccepted == nil {
				t.Fatal("resync lost disconnected terminal evidence")
			}
			emitResync()
			awaitSnapshot("2")
			// Generation replacement is exposed as a new authoritative cut so the
			// runtime ends the old watch rather than silently rebinding it.
			server.Broadcast(ref, "test/human-survived", struct{}{})
			for {
				select {
				case n := <-human.Notifications():
					if n.Method == "test/human-survived" {
						return
					}
				case <-ctx.Done():
					t.Fatal("human subscription lost during resync")
				}
			}
		})
	}
}

// A same-target history rotation (an index rebuild behind a resync: new epoch
// and incarnation, same ref, instance and boot generation) is a transient
// rebuild, which the watch contract says must recover without re-registration.
// The subscription must re-anchor on the fresh authoritative cut and keep
// delivering recorded evidence.
func TestManagerWatchSurvivesSameTargetHistoryRotation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var reads atomic.Int32
	h := newObservationRotationHarness(t, func(p appwire.ThreadReadParams, read appwire.ThreadReadResponse) (appwire.ThreadReadResponse, error) {
		if p.IncludeTurns {
			switch reads.Add(1) {
			case 1:
				// The watch's initial subscribe: an unrotated history.
				read.Epoch = 1
				read.Snapshot = &appwire.SnapshotIdentity{Incarnation: "history-a", Length: 1}
			default:
				// Every later read serves the rebuilt history: a new epoch and
				// incarnation for the same target.
				read.Epoch = 2
				read.Snapshot = &appwire.SnapshotIdentity{Incarnation: "history-b", Length: 2}
			}
		}
		return read, nil
	})
	defer h.server.Shutdown(ctx)
	updates, err := h.bound.Watch(ctx, appwire.SessionWatchRequest{Ref: h.ref, Completion: true})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case u := <-updates:
		if u.Snapshot == nil || u.Snapshot.Snapshot == nil || u.Snapshot.Snapshot.Incarnation != "history-a" {
			t.Fatalf("missing unrotated first cut: %+v", u)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	h.emitResync(t)
	// The re-read after the resync serves the rotated history. The runtime must
	// re-anchor the subscription on that cut rather than ending the watch: the
	// updates channel must stay open and deliver the authoritative snapshot.
	for {
		select {
		case u, ok := <-updates:
			if !ok {
				t.Fatal("subscription died on a same-target history rotation; recorded evidence after the rebuild can no longer deliver")
			}
			if u.Snapshot != nil && u.Snapshot.Snapshot != nil && u.Snapshot.Snapshot.Incarnation == "history-b" {
				if u.Snapshot.Epoch != 2 {
					t.Fatalf("re-anchor cut kept the pre-rotation epoch: %+v", u.Snapshot)
				}
				goto reanchored
			}
		case <-ctx.Done():
			t.Fatalf("re-anchor cut never arrived: %v", ctx.Err())
		}
	}
reanchored:
	// Recorded evidence that lands after the rotation must still deliver on
	// the same subscription, without any re-registration.
	accepted := true
	item := appwire.ThreadItem{ID: "rotated-done", TranscriptKey: "rotated-done", Observation: &appwire.SessionObservationMetadata{
		TurnID: "watched-turn", EntryID: "rotated-done", EndTurn: true, EndReason: "done", TerminalAccepted: &accepted, CausalKnown: true,
	}}
	h.pool.emit(t, *appwire.NotificationMessage(appwire.NotifyHistoryUpdated, appwire.HistoryUpdatedParams{Ref: h.ref, ThreadID: "target", BootGeneration: "1", Epoch: 2, Snapshot: appwire.SnapshotIdentity{Incarnation: "history-b", Length: 3}, Items: []appwire.ThreadItem{item}}).Notification)
	for {
		select {
		case u, ok := <-updates:
			if !ok {
				t.Fatal("subscription died before rotated terminal evidence delivered")
			}
			if u.Event == "communicate" && u.Metadata.EntryID == "rotated-done" {
				if u.Metadata.TerminalAccepted == nil || !*u.Metadata.TerminalAccepted {
					t.Fatalf("rotated terminal evidence lost its acceptance verdict: %+v", u.Metadata)
				}
				return
			}
		case <-ctx.Done():
			t.Fatalf("recorded evidence after the rotation never delivered: %v", ctx.Err())
		}
	}
}

type observationRotationHarness struct {
	server *appserver.Server
	pool   *aliasRelayPool
	ref    string
	bound  *boundSessionOperations
}

func newObservationRotationHarness(t *testing.T, mutate func(appwire.ThreadReadParams, appwire.ThreadReadResponse) (appwire.ThreadReadResponse, error)) *observationRotationHarness {
	t.Helper()
	pool := &aliasRelayPool{}
	targetSource := &aliasRelaySource{pool: pool}
	sources := appsource.NewRegistry()
	sources.Add(targetSource)
	ref := "local:target"
	cfg := testWebConfig(t, hubcore.WebConfig{})
	local := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
		return []appsource.LocalDaemonEntry{{Entry: rendezvous.Entry{Protocol: appwire.ProtocolVersion, SourceID: "local", SessionID: "manager", InstanceID: "manager", WorkspaceRef: "local:manager"}, SessionID: "manager", Manager: true}}
	}, nil)
	server := appserver.NewServer(appserver.ServerConfig{})
	owner := &sessionOperations{cfg: cfg, sources: sources, server: server, relays: newHubRelay(server, cfg, sources)}
	appserver.HandleTyped(server.Router(), appwire.MethodThreadRead, func(ctx context.Context, p appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		read, err := owner.Read(ctx, p)
		if err != nil {
			return read, err
		}
		read.Thread.Evener.InstanceID, read.BootGeneration = "instance", "1"
		return mutate(p, read)
	})
	return &observationRotationHarness{
		server: server,
		pool:   pool,
		ref:    ref,
		bound:  &boundSessionOperations{owner: owner, local: local, binding: appwire.SessionBinding{Ref: "local:manager", InstanceID: "manager", BindingID: "binding"}},
	}
}

func (h *observationRotationHarness) shutdown() {
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = h.server.Shutdown(shutdownCtx)
}

func (h *observationRotationHarness) emitResync(t *testing.T) {
	t.Helper()
	h.pool.emit(t, *appwire.NotificationMessage(appwire.NotifyEvenerThreadResync, appwire.ThreadResyncParams{Ref: h.ref, ThreadID: "target"}).Notification)
}

func (h *observationRotationHarness) awaitSnapshot(ctx context.Context, t *testing.T, updates <-chan appwire.SessionWatchUpdate, incarnation string) {
	t.Helper()
	for {
		select {
		case u, ok := <-updates:
			if !ok {
				t.Fatalf("subscription closed before the %s snapshot", incarnation)
			}
			if u.Snapshot != nil && u.Snapshot.Snapshot != nil && u.Snapshot.Snapshot.Incarnation == incarnation {
				return
			}
		case <-ctx.Done():
			t.Fatalf("%s snapshot never arrived: %v", incarnation, ctx.Err())
		}
	}
}

// A rotation that lands between a watch read and its gap paging answers the
// gap read with a stale cursor. That answer is not fatal: the watch asks for
// the latest cut once and re-anchors instead of ending the subscription
// (issue #5669, path 2).
func TestManagerWatchRecoversFromStaleMidRead(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var reads atomic.Int32
	h := newObservationRotationHarness(t, func(p appwire.ThreadReadParams, read appwire.ThreadReadResponse) (appwire.ThreadReadResponse, error) {
		if !p.IncludeTurns {
			return read, nil
		}
		switch reads.Add(1) {
		case 1:
			read.Epoch = 1
			read.Snapshot = &appwire.SnapshotIdentity{Incarnation: "history-a", Length: 1}
		case 2:
			return appwire.ThreadReadResponse{}, appwire.TranscriptItemCursorStale()
		default:
			read.Epoch = 2
			read.Snapshot = &appwire.SnapshotIdentity{Incarnation: "history-b", Length: 2}
		}
		return read, nil
	})
	t.Cleanup(h.shutdown)
	updates, err := h.bound.Watch(ctx, appwire.SessionWatchRequest{Ref: h.ref, Completion: true})
	if err != nil {
		t.Fatal(err)
	}
	h.awaitSnapshot(ctx, t, updates, "history-a")
	h.emitResync(t)
	h.awaitSnapshot(ctx, t, updates, "history-b")
	if got := reads.Load(); got != 3 {
		t.Fatalf("history reads = %d, want the stale read plus one fresh re-read", got)
	}
}

// On a same-target re-anchor, the rebuilt history's latest window is capped at
// one page. The watch must page that history back to the pre-rebuild held
// window, or a terminal older than the latest page strands the watch with no
// completion (issue #5669, path 3).
func TestManagerWatchReanchorPagesTheRebuiltGap(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var reads, pages atomic.Int32
	heldPosition := appwire.ThreadItemPosition{Entry: 10}
	freshPosition := appwire.ThreadItemPosition{Entry: 50}
	accepted := true
	gapItem := appwire.ThreadItem{
		ID: "gap-done", TranscriptKey: "gap-done", Position: &heldPosition,
		Observation: &appwire.SessionObservationMetadata{TurnID: "gap", EntryID: "gap-done", EndTurn: true, EndReason: "done", TerminalAccepted: &accepted, CausalKnown: true},
	}
	h := newObservationRotationHarness(t, func(p appwire.ThreadReadParams, read appwire.ThreadReadResponse) (appwire.ThreadReadResponse, error) {
		if !p.IncludeTurns {
			return read, nil
		}
		switch reads.Add(1) {
		case 1:
			read.Epoch = 1
			read.Snapshot = &appwire.SnapshotIdentity{Incarnation: "history-a", Length: 1}
			read.Thread.Turns = []appwire.Turn{{ID: "held", Items: []appwire.ThreadItem{{ID: "held-item", Position: &heldPosition}}}}
		default:
			read.Epoch = 2
			read.Snapshot = &appwire.SnapshotIdentity{Incarnation: "history-b", Length: 51}
			read.OlderCursor = "older-1"
			read.Thread.Turns = []appwire.Turn{{ID: "fresh", Items: []appwire.ThreadItem{{ID: "fresh-item", Position: &freshPosition}}}}
		}
		return read, nil
	})
	t.Cleanup(h.shutdown)
	appserver.HandleTyped(h.server.Router(), appwire.MethodThreadTurnsList, func(_ context.Context, params appwire.ThreadTurnsListParams) (appwire.ThreadTurnsListResponse, error) {
		if params.Ref != h.ref || params.Cursor != "older-1" {
			t.Errorf("gap page request = ref %q cursor %q, want %q and older-1", params.Ref, params.Cursor, h.ref)
		}
		pages.Add(1)
		return appwire.ThreadTurnsListResponse{
			Data:           []appwire.Turn{{ID: "gap", Items: []appwire.ThreadItem{gapItem}}},
			Snapshot:       &appwire.SnapshotIdentity{Incarnation: "history-b", Length: 51},
			BootGeneration: "1",
			Epoch:          2,
		}, nil
	})
	updates, err := h.bound.Watch(ctx, appwire.SessionWatchRequest{Ref: h.ref, Completion: true})
	if err != nil {
		t.Fatal(err)
	}
	h.awaitSnapshot(ctx, t, updates, "history-a")
	h.emitResync(t)
	h.awaitSnapshot(ctx, t, updates, "history-b")
	for {
		select {
		case u, ok := <-updates:
			if !ok {
				t.Fatal("subscription closed before the rebuilt gap evidence replayed")
			}
			if u.Event == "communicate" && u.Metadata.EntryID == "gap-done" {
				if pages.Load() != 1 {
					t.Fatalf("gap pages = %d, want one", pages.Load())
				}
				return
			}
		case <-ctx.Done():
			t.Fatalf("rebuilt gap evidence never replayed: %v", ctx.Err())
		}
	}
}

func TestManagerWatchSharedRemoteSubscribersAndAliases(t *testing.T) {
	testManagerWatchSharedRemoteSubscribersAndAliases(t, nil)
}

func TestManagerWatchRejectsMalformedSharedEvidence(t *testing.T) {
	for _, event := range []string{"approval", "question", "history"} {
		for _, target := range []string{"wrong-ref", "null-ref", "untargeted"} {
			t.Run(event+"/"+target, func(t *testing.T) {
				params := map[string]any{"invalidEvidence": true}
				if target != "untargeted" {
					params["threadId"] = "child-thread"
					params["ref"] = nil
					if target == "wrong-ref" {
						params["ref"] = 1
					}
				}
				method := appwire.NotifyEvenerSandboxEscalationRequested
				switch event {
				case "approval":
					params["requestId"] = "child-request"
				case "question":
					method = appwire.NotifyThreadStatusChanged
					params["askPending"] = true
				case "history":
					method = appwire.NotifyHistoryUpdated
					accepted := true
					params["items"] = []appwire.ThreadItem{{ID: "invalid-evidence", Observation: &appwire.SessionObservationMetadata{TurnID: "turn", CausalKnown: true, EndTurn: true, EndReason: "done", TerminalAccepted: &accepted}}}
				}
				raw, err := json.Marshal(params)
				if err != nil {
					t.Fatal(err)
				}
				testManagerWatchSharedRemoteSubscribersAndAliases(t, &appwire.Notification{Method: method, Params: raw})
			})
		}
	}
}

func watchRemoteSource(ctx context.Context, t *testing.T, source *aliasRelaySource) *appsource.RemoteHubSource {
	t.Helper()
	remoteSources := appsource.NewRegistry()
	remoteSources.Add(source)
	// The remote peer is a current hub, so it carries a hub identity and
	// advertises session tools over Initialize.
	remoteServer := newHubAppServer(testWebConfig(t, hubcore.WebConfig{HubID: "hub-test"}), remoteSources)
	t.Cleanup(func() { _ = remoteServer.Shutdown(context.Background()) })
	remoteHTTP := httptest.NewServer(http.HandlerFunc(remoteServer.ServeWebSocket))
	t.Cleanup(remoteHTTP.Close)
	remoteClient := dialHubRPC(t, remoteHTTP)
	t.Cleanup(func() { _ = remoteClient.Close() })
	if _, err := remoteClient.Initialize(ctx, appwire.InitializeParams{}); err != nil {
		t.Fatal(err)
	}
	return appsource.NewRemoteHubSource("remote", nil, func(context.Context, string) (*appwire.Client, error) { return remoteClient, nil })
}

func watchManagerBinding(owner *sessionOperations, id string, project bool) *boundSessionOperations {
	local := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
		entry := rendezvous.Entry{Protocol: appwire.ProtocolVersion, SourceID: "local", SessionID: id, InstanceID: id, WorkspaceRef: "local:" + id}
		return []appsource.LocalDaemonEntry{{Entry: entry, SessionID: id, Manager: true, ProjectManager: project}}
	}, nil)
	return &boundSessionOperations{owner: owner, local: local, binding: appwire.SessionBinding{Ref: "local:" + id, InstanceID: id, BindingID: id}}
}

func TestProjectManagerWatchPausesAndRecoversOnCurrentRemoteSnapshot(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	upstream := &aliasRelaySource{pool: &aliasRelayPool{}}
	sources := appsource.NewRegistry()
	sources.Add(watchRemoteSource(ctx, t, upstream))
	cfg := testWebConfig(t, hubcore.WebConfig{})
	server := newHubAppServer(cfg, sources)
	defer server.Shutdown(ctx)
	owner := &sessionOperations{cfg: cfg, sources: sources, server: server}
	navigation := managerProjectFixture(t, owner)
	project := watchManagerBinding(owner, "manager", true)
	global := watchManagerBinding(owner, "global", false)
	req := appwire.SessionWatchRequest{Ref: "remote:shared", Events: []string{"question", "status"}}
	setWatchRepository(navigation, "")
	if _, err := project.Watch(ctx, req); err == nil || upstream.acquireCallCount() != 0 {
		t.Fatal("denied watch reached the remote worker")
	}
	setWatchRepository(navigation, "example.org/repo")
	watch := func(b *boundSessionOperations) <-chan appwire.SessionWatchUpdate {
		t.Helper()
		updates, err := b.Watch(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		if u := testwait.Receive(t, "initial snapshot", updates); u.Snapshot == nil || u.Metadata.Ref != req.Ref {
			t.Fatalf("initial = %+v", u)
		}
		return updates
	}
	scoped, all := watch(project), watch(global)
	next := func(updates <-chan appwire.SessionWatchUpdate, event string) {
		t.Helper()
		for {
			u := testwait.Receive(t, event, updates)
			if u.Snapshot != nil || u.Notification != nil && u.Notification.Method == appwire.NotifyEvenerThreadResync {
				continue
			}
			if u.Event != event || u.Metadata.Ref != req.Ref {
				t.Fatalf("update = %+v, want %s", u, event)
			}
			return
		}
	}
	emit := func() {
		upstream.pool.emit(t, appwire.Notification{Method: appwire.NotifyThreadStatusChanged, Params: json.RawMessage(`{"ref":"local:shared","threadId":"shared","askPending":true}`)})
		next(all, "question")
		next(all, "status")
	}
	emit()
	// The same frame emits question then status. Leave the status pending.
	next(scoped, "question")
	setWatchRepository(navigation, "")
	owner.rosterBroker().Republish()
	testwait.Until(t, "only Global watching the target", func() bool { return server.SubscriberCount(req.Ref) == 1 })
	emit()
	setWatchRepository(navigation, "example.org/repo")
	owner.rosterBroker().Republish()
	if u := testwait.Receive(t, "current remote snapshot", scoped); u.Snapshot == nil || u.Metadata.Ref != req.Ref {
		t.Fatalf("first scoped update after recovery = %+v", u)
	}
	emit()
	next(scoped, "question")
	next(scoped, "status")

	// A target can disappear while its subscription is paused. The owner
	// confirms deletion when it comes back without the row.
	setWatchRepository(navigation, "")
	owner.rosterBroker().Republish()
	testwait.Until(t, "scoped watch paused", func() bool { return server.SubscriberCount(req.Ref) == 1 })
	sources.Add(&scriptedSource{id: "remote", onMetadataRead: func(_ context.Context, ref string) (appwire.ThreadReadResponse, error) {
		return appwire.ThreadReadResponse{}, targetDeletedError(ref, "")
	}})
	navigation.mu.Lock()
	navigation.inputs.SessionProjects = maps.Clone(navigation.inputs.SessionProjects)
	delete(navigation.inputs.SessionProjects, req.Ref)
	navigation.revision++
	navigation.mu.Unlock()
	owner.rosterBroker().Republish()
	if _, open := <-scoped; open || ctx.Err() != nil {
		t.Fatalf("deleted target: stream open=%t context=%v", open, ctx.Err())
	}
}

func testManagerWatchSharedRemoteSubscribersAndAliases(t *testing.T, malformed *appwire.Notification) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	pool := &aliasRelayPool{}
	source := &aliasRelaySource{pool: pool, canonicalRefs: map[string]appwire.Ref{
		"root-thread":  {SourceID: "local", ThreadID: "root-thread"},
		"child-thread": {SourceID: "local", ThreadID: "root-thread"},
	}}
	remote := watchRemoteSource(ctx, t, source)
	local := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
		var entries []appsource.LocalDaemonEntry
		for _, id := range []string{"manager-one", "manager-two"} {
			entries = append(entries, appsource.LocalDaemonEntry{Entry: rendezvous.Entry{Protocol: appwire.ProtocolVersion, SourceID: "local", SessionID: id, InstanceID: id, WorkspaceRef: "local:" + id}, SessionID: id, Manager: true})
		}
		return entries
	}, nil)
	sources := appsource.NewRegistry()
	sources.Add(local)
	sources.Add(remote)
	prefix := "remote:"
	if malformed != nil {
		// Exercise raw malformed fanout at the shared relay, before a remote
		// source's wire decoder can drop or rewrite the invalid identity.
		sources.Add(source)
		prefix = "local:"
	}
	cfg := testWebConfig(t, hubcore.WebConfig{})
	server := newHubAppServer(cfg, sources)
	defer server.Shutdown(ctx)
	owner := &sessionOperations{cfg: cfg, sources: sources, server: server}
	binding := func(id string) *boundSessionOperations {
		return &boundSessionOperations{owner: owner, local: local, binding: appwire.SessionBinding{Ref: "local:" + id, InstanceID: id, BindingID: id}}
	}
	hub := httptest.NewServer(http.HandlerFunc(server.ServeWebSocket))
	defer hub.Close()
	human := dialHubRPC(t, hub)
	defer human.Close()
	if _, err := human.Initialize(ctx, appwire.InitializeParams{}); err != nil {
		t.Fatal(err)
	}
	if _, err := human.ThreadRead(ctx, appwire.ThreadReadParams{Ref: prefix + "root-thread", Subscribe: true}); err != nil {
		t.Fatal(err)
	}
	watch := func(c context.Context, manager, target string) <-chan appwire.SessionWatchUpdate {
		t.Helper()
		updates, err := binding(manager).Watch(c, appwire.SessionWatchRequest{Ref: prefix + target, Events: []string{"question", "approval", "communicate"}})
		if err != nil {
			t.Fatal(err)
		}
		select {
		case first := <-updates:
			if first.Snapshot == nil {
				t.Fatalf("initial=%+v", first)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		return updates
	}
	firstCtx, clearFirst := context.WithCancel(ctx)
	defer clearFirst()
	first := watch(firstCtx, "manager-one", "root-thread")
	second := watch(ctx, "manager-two", "root-thread")
	child := watch(ctx, "manager-two", "child-thread")
	if got := server.SubscriberCount(prefix + "root-thread"); got != 3 {
		t.Fatalf("root subscribers=%d, want human and two Managers", got)
	}
	if got := source.acquireCallCount(); got != 1 {
		t.Fatalf("canonical upstream acquisitions=%d", got)
	}
	entrySuffix := ""
	alias := "ref"
	emit := func(target, event string) {
		var method string
		var params any
		ref := "local:" + target
		switch event {
		case "question":
			pending := true
			method, params = appwire.NotifyThreadStatusChanged, appwire.ThreadStatusChangedParams{Ref: ref, ThreadID: target, AskPending: &pending}
		case "approval":
			method, params = appwire.NotifyEvenerSandboxEscalationRequested, map[string]any{"ref": ref, "threadId": target, "requestId": target}
		case "communicate":
			accepted := true
			method, params = appwire.NotifyHistoryUpdated, appwire.HistoryUpdatedParams{Ref: ref, ThreadID: target, Items: []appwire.ThreadItem{{ID: target + entrySuffix, Observation: &appwire.SessionObservationMetadata{EntryID: target + entrySuffix, TurnID: "turn", CausalKnown: true, EndTurn: true, EndReason: "done", TerminalAccepted: &accepted}}}}
		}
		raw, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]any
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
		switch alias {
		case "threadId":
			delete(fields, "ref")
		case "ref-precedence":
			fields["threadId"] = "child-thread"
			if target == "child-thread" {
				fields["threadId"] = "root-thread"
			}
		}
		raw, err = json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		pool.emit(t, appwire.Notification{Method: method, Params: raw})
	}
	next := func(ch <-chan appwire.SessionWatchUpdate, event, ref string) {
		t.Helper()
		for {
			select {
			case u, ok := <-ch:
				if !ok || u.Metadata.Ref != prefix+ref {
					t.Fatalf("event=%+v open=%t, want %s for %s", u, ok, event, ref)
				}
				if u.Snapshot != nil || u.Notification != nil && u.Notification.Method == appwire.NotifyEvenerThreadResync {
					continue
				}
				invalid := u.Metadata.EntryID == "invalid-evidence"
				if u.Notification != nil {
					var fields map[string]any
					if err := json.Unmarshal(u.Notification.Params, &fields); err != nil {
						t.Fatal(err)
					}
					invalid = invalid || fields["invalidEvidence"] == true
					if !invalid {
						if target, present := fields["ref"]; present {
							if target != prefix+ref {
								t.Fatalf("notification target=%v, want %s", target, prefix+ref)
							}
						} else if fields["threadId"] != ref {
							t.Fatalf("notification threadId=%v, want %s", fields["threadId"], ref)
						}
					}
				}
				if invalid {
					t.Fatalf("malformed frame acquired watched target identity: %+v", u)
				}
				if u.Event == "communicate" && u.Metadata.EntryID != ref+entrySuffix {
					t.Fatalf("recorded entry=%s, want %s", u.Metadata.EntryID, ref+entrySuffix)
				}
				if u.Event != event {
					t.Fatalf("event=%+v, want %s", u, event)
				}
				return
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
	}
	if malformed != nil {
		pool.emit(t, *malformed)
	}
	for _, alias = range []string{"ref", "threadId", "ref-precedence"} {
		entrySuffix = "-" + alias
		for _, event := range []string{"question", "approval", "communicate"} {
			emit("child-thread", event)
			emit("root-thread", event)
			next(child, event, "child-thread")
			next(first, event, "root-thread")
			next(second, event, "root-thread")
		}
	}
	// Stage one update, left unread on the first Manager's channel, so a real
	// update is in flight when the watch is cancelled below: the state the
	// original CI failure observed.
	//
	// The marker and the staged entry travel in ONE history notification, and
	// Watch turns a notification into one update per item, consecutively. So
	// once the marker has been consumed, the staged entry is the next send
	// this watch can make: it is inside its own item loop, and a refresh
	// snapshot is published only from the loop's readDone arm, which that loop
	// cannot reach until the items are done. That is what makes the wait below
	// load-bearing. A bare "buffer is nonempty" wait is satisfied by a delayed
	// snapshot from the remote relay's startup resync, and cancellation then
	// races a staged entry that was never produced, so the drain fails on a
	// watch that behaved correctly.
	const (
		stagedMarkerEntry = "root-thread-stage-marker"
		stagedEntry       = "root-thread-queued"
	)
	emitStaged := func() {
		accepted := true
		items := make([]appwire.ThreadItem, 0, 2)
		for _, entry := range []string{stagedMarkerEntry, stagedEntry} {
			items = append(items, appwire.ThreadItem{ID: entry, Observation: &appwire.SessionObservationMetadata{EntryID: entry, TurnID: "turn", CausalKnown: true, EndTurn: true, EndReason: "done", TerminalAccepted: &accepted}})
		}
		raw, err := json.Marshal(appwire.HistoryUpdatedParams{Ref: "local:root-thread", ThreadID: "root-thread", Items: items})
		if err != nil {
			t.Fatal(err)
		}
		pool.emit(t, appwire.Notification{Method: appwire.NotifyHistoryUpdated, Params: raw})
	}
	// ordinary reports whether an update is a delivered observation rather
	// than a frame the watch re-sends on its own.
	ordinary := func(u appwire.SessionWatchUpdate) bool {
		return u.Snapshot == nil && (u.Notification == nil || u.Notification.Method != appwire.NotifyEvenerThreadResync)
	}
	// awaitStaged consumes updates until it has seen every wanted entry,
	// skipping the frames the watch re-sends on its own. An ordinary update
	// outside the wanted set fails: the staged notification is the only
	// observation either Manager should receive here, and an entry arriving
	// ahead of its marker breaks the ordering the wait below depends on.
	awaitStaged := func(ch <-chan appwire.SessionWatchUpdate, want ...string) {
		t.Helper()
		remaining := make(map[string]bool, len(want))
		for _, entry := range want {
			remaining[entry] = true
		}
		for len(remaining) != 0 {
			select {
			case u, open := <-ch:
				if !open {
					t.Fatalf("watch closed before the staged entries %v arrived", want)
				}
				if !ordinary(u) {
					continue
				}
				if !remaining[u.Metadata.EntryID] {
					t.Fatalf("staged notification delivered an unrequested update: entry=%s event=%s", u.Metadata.EntryID, u.Event)
				}
				delete(remaining, u.Metadata.EntryID)
			case <-ctx.Done():
				t.Fatalf("staged entries %v never arrived", want)
			}
		}
	}
	emitStaged()
	awaitStaged(second, stagedMarkerEntry, stagedEntry)
	// Consuming the marker is the completion the wait below awaits: only then
	// is the staged entry the next send, so a nonempty buffer holds it and not
	// something the watch re-sent.
	awaitStaged(first, stagedMarkerEntry)
	testwait.Until(t, "the first Manager's watch to buffer the staged update", func() bool {
		return len(first) >= 1
	})
	clearFirst()
	// What a cancelled subscriber is guaranteed not to receive: an update
	// produced AFTER the cancellation. Watch re-checks the watch context before
	// turning a notification into an update, so a notification that arrives
	// once the context is cancelled ends the stream instead of delivering.
	// What may still be in flight: an update produced before the clear. Watch's
	// update channel is buffered, and cancellation discards nothing already
	// sent to it, so such an update stays readable afterwards; the send that
	// hands one over races the context check and may win. So emit under a new
	// entry identity, drain to the close, and require every delivered update to
	// be the staged one: a stray ordinary update is a failure, not a pass.
	entrySuffix = "-after-clear"
	emit("root-thread", "communicate")
	next(second, "communicate", "root-thread")
	sawStaged := false
	for {
		var u appwire.SessionWatchUpdate
		var open bool
		select {
		case u, open = <-first:
		case <-ctx.Done():
			t.Fatal("cleared watch never closed")
		}
		if !open {
			break
		}
		if !ordinary(u) {
			continue
		}
		switch {
		case u.Metadata.EntryID == stagedEntry && u.Event == "communicate":
			sawStaged = true
		case u.Metadata.EntryID == "root-thread-after-clear":
			t.Fatalf("cleared watch delivered an update produced after cancellation: entry=%s event=%s", u.Metadata.EntryID, u.Event)
		default:
			t.Fatalf("cleared watch delivered an update outside the staged observation: entry=%s event=%s", u.Metadata.EntryID, u.Event)
		}
	}
	if !sawStaged {
		t.Fatal("cleared watch never delivered the update buffered before cancellation")
	}
	// The close is the await: Watch runs its cleanup before closing the
	// channel, so by here the cancelled watch's connection has withdrawn its
	// subscription. Sampling the count before the close races that teardown.
	if got := server.SubscriberCount(prefix + "root-thread"); got != 2 {
		t.Fatalf("after clear subscribers=%d, want human plus second Manager", got)
	}
	// The human's original connection remains subscribed throughout attachment
	// and clear. Require a newly emitted event, not an earlier buffered one.
	humanSawMalformed := false
	for {
		select {
		case n := <-human.Notifications():
			var fields map[string]any
			if err := json.Unmarshal(n.Params, &fields); err != nil {
				t.Fatal(err)
			}
			if fields["invalidEvidence"] == true {
				humanSawMalformed = true
				continue
			}
			if n.Method == appwire.NotifyHistoryUpdated {
				var history appwire.HistoryUpdatedParams
				if err := json.Unmarshal(n.Params, &history); err != nil {
					t.Fatal(err)
				}
				for _, item := range history.Items {
					if item.ID == "root-thread-after-clear" {
						if malformed != nil && !humanSawMalformed {
							t.Fatal("human relay lost unchanged malformed fanout")
						}
						return
					}
				}
			}
		case <-ctx.Done():
			t.Fatal("human lost its shared subscription")
		}
	}
}
