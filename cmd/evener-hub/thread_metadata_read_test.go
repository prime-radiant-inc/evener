package hub

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
	daemonserver "primeradiant.com/evener/server"
)

func seedPastMetadataSession(t *testing.T, id string) (hubcore.WebConfig, string) {
	t.Helper()
	idx, sessionID, stateDir := seedPastProjectState(t, "project-meta", id, schema.SessionMeta{
		Name:      "Metadata Preview Session",
		ProfileID: "anthropic",
		Model:     "claude-sonnet-4-5",
		Manager:   true,
		EnvInfo: schema.EnvironmentInfo{
			WorkingDir:   "/work/meta-preview",
			GitBranch:    "work/metadata",
			GitOriginURL: "https://builder@git.example/team/widgets.git?view=internal#checkout",
		},
		CreatedAt: time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC),
	}, func(stateDir, sessionID string) {
		path := filepath.Join(stateDir, "sessions", sessionID+".transcript.jsonl")
		w, err := transcript.NewWriter(path, transcript.Header{SessionID: sessionID})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Record(schema.Turn{
			Format:   schema.TurnFormatIdentity,
			TurnID:   "turn_1",
			TurnKind: schema.TurnSpanExecution,
			Kind:     schema.TurnUserInput,
			Message:  llm.User("hello metadata"),
		}, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		indexPastTranscriptForTest(t, stateDir, sessionID)
	})
	return hubcore.WebConfig{Past: idx}, filepath.Join(stateDir, "sessions", sessionID+".transcript.jsonl")
}

func checkMetadataSessionGit(t *testing.T, thread appwire.Thread) {
	t.Helper()
	if thread.GitInfo == nil {
		t.Fatal("thread read omitted the recorded Git identity")
	}
	if thread.GitInfo.Branch != "work/metadata" || thread.GitInfo.OriginURL != "https://git.example/team/widgets.git" {
		t.Error("thread read did not return the recorded branch and sanitized origin")
	}
}

func TestHubRPCThreadMetadataReadLiveDoesNotSubscribe(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	const id = "02wMz5Txv5aIxgf9yMeta1"
	const ref = "local:" + id
	cfg, path := seedPastMetadataSession(t, id)

	daemon := daemonserver.NewServer(daemonserver.ServerConfig{ACPHarness: "fixture"})
	defer daemon.Close()
	identity, err := daemonserver.PrepareAppIdentityForRef("local", id, ref, path)
	if err != nil {
		t.Fatal(err)
	}
	daemon.ReplaceAppIdentity(identity.WithBootGeneration("9"), nil)
	daemon.SetACPHarnessFailure("fixture")
	daemon.SetACPHarnessDiagnostic(&appwire.HarnessDiagnostic{Class: "exited"}, "rendered detail")

	upstream := httptest.NewServer(http.HandlerFunc(daemon.AppServer().ServeWebSocket))
	defer upstream.Close()
	source := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
		return []appsource.LocalDaemonEntry{{
			Entry: rendezvous.Entry{
				Protocol:     appwire.ProtocolVersion,
				Endpoint:     upstream.URL,
				SourceID:     "local",
				SessionID:    id,
				ThreadID:     id,
				WorkspaceRef: ref,
				InstanceID:   id,
			},
			SessionID: id,
		}}
	}, upstream.Client())
	sources := appsource.NewRegistry()
	sources.Add(source)

	hub := newHubAppServer(cfg, sources)
	defer hub.Shutdown(ctx)

	hubTransport, err := hub.NewInProcessTransport(ctx)
	if err != nil {
		t.Fatal(err)
	}
	client := appwire.NewClient(hubTransport)
	client.Start(ctx)
	defer client.Close()
	if _, err := client.Initialize(ctx, appwire.InitializeParams{}); err != nil {
		t.Fatal(err)
	}

	var resp appwire.ThreadReadResponse
	if err := client.Request(ctx, appwire.MethodEvenerThreadMetadataRead, appwire.ThreadMetadataReadParams{Ref: ref}, &resp); err != nil {
		t.Fatalf("evener/thread/metadata/read: %v", err)
	}
	if resp.Thread.Evener.HarnessFailure != nil || resp.Thread.Evener.HarnessFailureText != "" {
		t.Fatalf("metadata read carries the harness failure: %+v %q", resp.Thread.Evener.HarnessFailure, resp.Thread.Evener.HarnessFailureText)
	}
	if resp.Thread.ID != id {
		t.Fatalf("thread ID = %q, want %q", resp.Thread.ID, id)
	}
	if len(resp.Thread.Turns) != 0 {
		t.Fatalf("turns = %d, want 0", len(resp.Thread.Turns))
	}
	if len(resp.Overlay) != 0 {
		t.Fatalf("overlay = %d, want 0", len(resp.Overlay))
	}
	if resp.Thread.Evener.Diagnostics != nil {
		t.Fatalf("diagnostics = %+v, want nil", resp.Thread.Evener.Diagnostics)
	}
	if got := hub.SubscriberCount(ref); got != 0 {
		t.Fatalf("hub subscribers = %d, want 0", got)
	}
	if got := daemon.AppServer().SubscriberCount(ref); got != 0 {
		t.Fatalf("daemon subscribers = %d, want 0", got)
	}

	// A separate client subscribing on the same ref continues working cleanly
	// when another client runs a metadata read alongside it.
	subTransport, err := hub.NewInProcessTransport(ctx)
	if err != nil {
		t.Fatal(err)
	}
	subClient := appwire.NewClient(subTransport)
	subClient.Start(ctx)
	defer subClient.Close()
	if _, err := subClient.Initialize(ctx, appwire.InitializeParams{}); err != nil {
		t.Fatal(err)
	}
	subscribed, err := subClient.ThreadRead(ctx, appwire.ThreadReadParams{Ref: ref, IncludeTurns: true, Subscribe: true})
	if err != nil {
		t.Fatalf("subscribed ThreadRead: %v", err)
	}
	checkMetadataSessionGit(t, subscribed.Thread)
	if got := hub.SubscriberCount(ref); got != 1 {
		t.Fatalf("hub subscribers after subscribe = %d, want 1", got)
	}
	var second appwire.ThreadReadResponse
	if err := client.Request(ctx, appwire.MethodEvenerThreadMetadataRead, appwire.ThreadMetadataReadParams{Ref: ref}, &second); err != nil {
		t.Fatalf("second evener/thread/metadata/read: %v", err)
	}
	if got := hub.SubscriberCount(ref); got != 1 {
		t.Fatalf("hub subscribers after metadata read = %d, want 1", got)
	}

	t.Run("strict-older-daemon-rejects-includeDiagnostics", func(t *testing.T) {
		const legacyID = "02wMz5Txv5aIxgf9yMeta4"
		const legacyRef = "local:" + legacyID
		legacyCfg, _ := seedPastMetadataSession(t, legacyID)

		// Mirror the v0.3.7 daemon's strict ThreadReadParams decoder, which had
		// no ThreadContentParams / includeDiagnostics field.
		v037AllowedFields := map[string]bool{
			"threadId":            true,
			"ref":                 true,
			"includeTurns":        true,
			"itemsView":           true,
			"subscribe":           true,
			"replaceSubscription": true,
			"itemLimit":           true,
			"requestGeneration":   true,
			"heldSnapshot":        true,
		}
		var sawSubscribe atomic.Bool
		legacyDaemon := appserver.NewServer(appserver.ServerConfig{ServerName: "daemon", SourceID: "local"})
		legacyDaemon.Router().Handle(appwire.MethodThreadRead, func(_ context.Context, raw json.RawMessage) (any, error) {
			var wireFields map[string]json.RawMessage
			if err := json.Unmarshal(raw, &wireFields); err != nil {
				return nil, appwire.InvalidParams(err.Error())
			}
			for key := range wireFields {
				if !v037AllowedFields[key] {
					return nil, appwire.InvalidParams("json: unknown field " + key)
				}
			}
			var params appwire.ThreadReadParams
			if err := json.Unmarshal(raw, &params); err != nil {
				return nil, appwire.InvalidParams(err.Error())
			}
			if params.Subscribe {
				sawSubscribe.Store(true)
			}
			return appwire.ThreadReadResponse{
				Thread: appwire.Thread{
					ID:        legacyID,
					SessionID: legacyID,
					Source:    "local",
					CWD:       "/work/live-legacy",
					Turns:     []appwire.Turn{{ID: "turn_live", Status: appwire.TurnStatusCompleted}},
					Evener: appwire.EvenerThread{
						Ref:           legacyRef,
						ContextWindow: 200000,
						Usage:         &appwire.EvenerUsage{InputTokens: 12345},
						Diagnostics:   &appwire.EvenerDiagnostics{Plugins: []appwire.EvenerPluginInfo{{Name: "superpowers"}}},
					},
				},
			}, nil
		})
		legacyHTTP := httptest.NewServer(http.HandlerFunc(legacyDaemon.ServeWebSocket))
		defer legacyHTTP.Close()
		legacySource := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
			return []appsource.LocalDaemonEntry{{
				Entry: rendezvous.Entry{
					Protocol:     appwire.ProtocolVersion,
					Endpoint:     "ws" + strings.TrimPrefix(legacyHTTP.URL, "http"),
					SourceID:     "local",
					SessionID:    legacyID,
					ThreadID:     legacyID,
					WorkspaceRef: legacyRef,
					InstanceID:   legacyID,
				},
				SessionID: legacyID,
			}}
		}, legacyHTTP.Client())
		legacySources := appsource.NewRegistry()
		legacySources.Add(legacySource)

		legacyHub := newHubAppServer(legacyCfg, legacySources)
		defer legacyHub.Shutdown(ctx)
		tr, err := legacyHub.NewInProcessTransport(ctx)
		if err != nil {
			t.Fatal(err)
		}
		rpc := appwire.NewClient(tr)
		rpc.Start(ctx)
		defer rpc.Close()
		if _, err := rpc.Initialize(ctx, appwire.InitializeParams{}); err != nil {
			t.Fatal(err)
		}

		var legacyResp appwire.ThreadReadResponse
		if err := rpc.Request(ctx, appwire.MethodEvenerThreadMetadataRead, appwire.ThreadMetadataReadParams{Ref: legacyRef}, &legacyResp); err != nil {
			t.Fatalf("evener/thread/metadata/read against strict older daemon: %v", err)
		}
		if legacyResp.Thread.Evener.Usage == nil || legacyResp.Thread.Evener.Usage.InputTokens != 12345 {
			t.Fatalf("live usage = %+v, want InputTokens=12345 (must not degrade to saved history on strict older daemon)", legacyResp.Thread.Evener.Usage)
		}
		if len(legacyResp.Thread.Turns) != 0 || legacyResp.Thread.Evener.Diagnostics != nil {
			t.Fatalf("legacy daemon metadata read leaked turns (%d) or diagnostics (%+v)", len(legacyResp.Thread.Turns), legacyResp.Thread.Evener.Diagnostics)
		}
		if sawSubscribe.Load() || legacyHub.SubscriberCount(legacyRef) != 0 {
			t.Fatalf("legacy daemon read subscribed: daemon=%v hubSubs=%d", sawSubscribe.Load(), legacyHub.SubscriberCount(legacyRef))
		}
	})

	t.Run("skips-past-diagnostics-rebuild-when-live-daemon-supplies-diagnostics", func(t *testing.T) {
		const liveID = "02wMz5Txv5aIxgf9yMeta5"
		const liveRef = "local:" + liveID
		liveCfg, liveTranscriptPath := seedPastMetadataSession(t, liveID)
		stateDir := filepath.Dir(filepath.Dir(liveTranscriptPath))
		// Place a directory at the delegate journal path so any saved-history
		// diagnostics rebuild fails immediately if readCore clears daemon
		// diagnostics before mergePastThreadForRead runs.
		journalPath := schema.SessionDelegateJournalPath(stateDir, liveID)
		if err := os.MkdirAll(journalPath, 0o755); err != nil {
			t.Fatal(err)
		}

		liveDaemon := appserver.NewServer(appserver.ServerConfig{ServerName: "daemon", SourceID: "local"})
		liveDaemon.Router().Handle(appwire.MethodThreadRead, func(_ context.Context, _ json.RawMessage) (any, error) {
			return appwire.ThreadReadResponse{
				Thread: appwire.Thread{
					ID:        liveID,
					SessionID: liveID,
					Source:    "local",
					CWD:       "/work/live-diag",
					Turns:     []appwire.Turn{{ID: "turn_live", Status: appwire.TurnStatusCompleted}},
					Evener: appwire.EvenerThread{
						Ref:         liveRef,
						Usage:       &appwire.EvenerUsage{InputTokens: 999},
						Diagnostics: &appwire.EvenerDiagnostics{Plugins: []appwire.EvenerPluginInfo{{Name: "superpowers"}}},
					},
				},
			}, nil
		})
		liveHTTP := httptest.NewServer(http.HandlerFunc(liveDaemon.ServeWebSocket))
		defer liveHTTP.Close()
		liveSource := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
			return []appsource.LocalDaemonEntry{{
				Entry: rendezvous.Entry{
					Protocol:     appwire.ProtocolVersion,
					Endpoint:     "ws" + strings.TrimPrefix(liveHTTP.URL, "http"),
					SourceID:     "local",
					SessionID:    liveID,
					ThreadID:     liveID,
					WorkspaceRef: liveRef,
					InstanceID:   liveID,
				},
				SessionID: liveID,
			}}
		}, liveHTTP.Client())
		liveSources := appsource.NewRegistry()
		liveSources.Add(liveSource)

		liveHub := newHubAppServer(liveCfg, liveSources)
		defer liveHub.Shutdown(ctx)
		tr, err := liveHub.NewInProcessTransport(ctx)
		if err != nil {
			t.Fatal(err)
		}
		rpc := appwire.NewClient(tr)
		rpc.Start(ctx)
		defer rpc.Close()
		if _, err := rpc.Initialize(ctx, appwire.InitializeParams{}); err != nil {
			t.Fatal(err)
		}

		var liveResp appwire.ThreadReadResponse
		if err := rpc.Request(ctx, appwire.MethodEvenerThreadMetadataRead, appwire.ThreadMetadataReadParams{Ref: liveRef}, &liveResp); err != nil {
			t.Fatalf("evener/thread/metadata/read rebuilt past diagnostics instead of preserving live diagnostics through merge: %v", err)
		}
		if liveResp.Thread.Evener.Usage == nil || liveResp.Thread.Evener.Usage.InputTokens != 999 {
			t.Fatalf("live usage = %+v, want InputTokens=999", liveResp.Thread.Evener.Usage)
		}
		if len(liveResp.Thread.Turns) != 0 || liveResp.Thread.Evener.Diagnostics != nil {
			t.Fatalf("metadata read leaked turns (%d) or diagnostics (%+v)", len(liveResp.Thread.Turns), liveResp.Thread.Evener.Diagnostics)
		}
	})
}

func TestHubRPCThreadMetadataReadSavedAndValidation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	const id = "02wMz5Txv5aIxgf9yMeta2"
	const ref = "local:" + id
	cfg, _ := seedPastMetadataSession(t, id)

	sources := appsource.NewRegistry()
	hub := newHubAppServer(cfg, sources)
	defer hub.Shutdown(ctx)

	transport, err := hub.NewInProcessTransport(ctx)
	if err != nil {
		t.Fatal(err)
	}
	client := appwire.NewClient(transport)
	client.Start(ctx)
	defer client.Close()
	if _, err := client.Initialize(ctx, appwire.InitializeParams{}); err != nil {
		t.Fatal(err)
	}

	// Saved session fallback returns metadata without turns, diagnostics, or a subscription.
	var saved appwire.ThreadReadResponse
	if err := client.Request(ctx, appwire.MethodEvenerThreadMetadataRead, appwire.ThreadMetadataReadParams{Ref: ref}, &saved); err != nil {
		t.Fatalf("saved metadata read: %v", err)
	}
	if saved.Thread.ID != id || saved.Thread.CWD != "/work/meta-preview" {
		t.Fatalf("saved thread = %+v, want id %q cwd /work/meta-preview", saved.Thread, id)
	}
	checkMetadataSessionGit(t, saved.Thread)
	if len(saved.Thread.Turns) != 0 || saved.Thread.Evener.Diagnostics != nil {
		t.Fatalf("saved metadata read leaked turns (%d) or diagnostics (%+v)", len(saved.Thread.Turns), saved.Thread.Evener.Diagnostics)
	}
	if got := hub.SubscriberCount(ref); got != 0 {
		t.Fatalf("hub subscribers after saved metadata read = %d, want 0", got)
	}

	// Empty and malformed refs fail with InvalidParams.
	for _, bad := range []string{"", "   ", "not-a-valid-ref"} {
		err := client.Request(ctx, appwire.MethodEvenerThreadMetadataRead, appwire.ThreadMetadataReadParams{Ref: bad}, &saved)
		var wireErr appwire.WireError
		if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeInvalidParams {
			t.Fatalf("ref %q error = %v, want InvalidParams", bad, err)
		}
	}

	// Durably deleted refs respect the deletion fence and return targetDeleted.
	deletions, err := hubcore.NewDeletionStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := deletions.Begin("project-meta-0000000000", []hubcore.DeletionTarget{{Ref: ref, ThreadID: id}}); err != nil {
		t.Fatal(err)
	}
	fencedCfg := cfg
	fencedCfg.DeletionStore = deletions
	fencedHub := newHubAppServer(fencedCfg, appsource.NewRegistry())
	defer fencedHub.Shutdown(ctx)
	fencedTransport, err := fencedHub.NewInProcessTransport(ctx)
	if err != nil {
		t.Fatal(err)
	}
	fencedClient := appwire.NewClient(fencedTransport)
	fencedClient.Start(ctx)
	defer fencedClient.Close()
	if _, err := fencedClient.Initialize(ctx, appwire.InitializeParams{}); err != nil {
		t.Fatal(err)
	}
	err = fencedClient.Request(ctx, appwire.MethodEvenerThreadMetadataRead, appwire.ThreadMetadataReadParams{Ref: ref}, &saved)
	var fencedErr appwire.WireError
	if !errors.As(err, &fencedErr) {
		t.Fatalf("deleted ref error = %T %v, want WireError", err, err)
	}
	data, ok := fencedErr.Data.(appwire.ErrorData)
	if !ok || data.MutationOutcome != appwire.MutationOutcomeTargetDeleted {
		t.Fatalf("deleted ref error data = %#v, want targetDeleted", fencedErr.Data)
	}
}

func TestHubRPCThreadMetadataReadRemoteSourceFallbackOnOlderPeer(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	remoteThread := appwire.Thread{
		ID:            "t1",
		CWD:           "/remote/work",
		ModelProvider: "anthropic",
		Turns: []appwire.Turn{{
			ID:     "turn_1",
			Status: appwire.TurnStatusCompleted,
		}},
		Evener: appwire.EvenerThread{
			Ref:             "local:t1",
			ReasoningEffort: "high",
			Goal:            &appwire.GoalState{Objective: "Remote hover goal", Status: "active"},
			Diagnostics:     &appwire.EvenerDiagnostics{Plugins: []appwire.EvenerPluginInfo{{Name: "superpowers"}}},
		},
	}

	t.Run("session-tools-peer-falls-back-without-diagnostics-flag", func(t *testing.T) {
		var sawMetadataCall atomic.Bool
		var capturedRaw json.RawMessage
		var capturedParams appwire.ThreadReadParams
		remoteClient, _ := newScriptedRemoteHub(t, func(method string, raw json.RawMessage) any {
			switch method {
			case appwire.MethodInitialize:
				return appwire.InitializeResponse{
					ProtocolVersion: appwire.ProtocolVersion,
					SourceID:        "local",
					Features:        appwire.FeatureSet{SessionTools: true},
				}
			case appwire.MethodEvenerThreadMetadataRead:
				sawMetadataCall.Store(true)
				return appwire.MethodNotFound(method)
			case appwire.MethodThreadRead:
				capturedRaw = append([]byte(nil), raw...)
				_ = json.Unmarshal(raw, &capturedParams)
				return appwire.ThreadReadResponse{Thread: remoteThread}
			default:
				return appwire.EmptyResponse{}
			}
		})
		source := appsource.NewRemoteHubSource("h1", nil, func(context.Context, string) (*appwire.Client, error) {
			return remoteClient, nil
		})
		srv := newWebSourceTestServer(t, source)
		rpc := dialHubRPCInitialized(t, srv)

		var resp appwire.ThreadReadResponse
		if err := rpc.Request(ctx, appwire.MethodEvenerThreadMetadataRead, appwire.ThreadMetadataReadParams{Ref: "h1:t1"}, &resp); err != nil {
			t.Fatalf("remote metadata read: %v", err)
		}
		if !sawMetadataCall.Load() {
			t.Fatal("controller did not attempt evener/thread/metadata/read on peer before falling back")
		}
		if capturedParams.Subscribe || capturedParams.IncludeTurns {
			t.Fatalf("remote fallback ThreadRead params = %+v, want Subscribe=false IncludeTurns=false", capturedParams)
		}
		if capturedParams.IncludeDiagnostics != nil || strings.Contains(string(capturedRaw), "includeDiagnostics") {
			t.Fatalf("remote fallback ThreadRead sent includeDiagnostics (%s), want omitted", string(capturedRaw))
		}
		if resp.Thread.Evener.Goal == nil || resp.Thread.Evener.Goal.Objective != "Remote hover goal" {
			t.Fatalf("remote goal = %+v, want Remote hover goal", resp.Thread.Evener.Goal)
		}
		if len(resp.Thread.Turns) != 0 || resp.Thread.Evener.Diagnostics != nil {
			t.Fatalf("remote metadata read leaked turns (%d) or diagnostics (%+v)", len(resp.Thread.Turns), resp.Thread.Evener.Diagnostics)
		}
	})

	t.Run("legacy-peer-without-session-tools-skips-thread-read", func(t *testing.T) {
		var sawMetadataCall atomic.Bool
		var threadReadCalls atomic.Int32
		remoteClient, _ := newScriptedRemoteHub(t, func(method string, raw json.RawMessage) any {
			switch method {
			case appwire.MethodInitialize:
				return appwire.InitializeResponse{
					ProtocolVersion: appwire.ProtocolVersion,
					SourceID:        "local",
					Features:        appwire.FeatureSet{},
				}
			case appwire.MethodEvenerThreadMetadataRead:
				sawMetadataCall.Store(true)
				return appwire.MethodNotFound(method)
			case appwire.MethodThreadRead:
				threadReadCalls.Add(1)
				return appwire.ThreadReadResponse{Thread: remoteThread}
			default:
				return appwire.EmptyResponse{}
			}
		})
		source := appsource.NewRemoteHubSource("h1", nil, func(context.Context, string) (*appwire.Client, error) {
			return remoteClient, nil
		})
		srv := newWebSourceTestServer(t, source)
		rpc := dialHubRPCInitialized(t, srv)

		var resp appwire.ThreadReadResponse
		err := rpc.Request(ctx, appwire.MethodEvenerThreadMetadataRead, appwire.ThreadMetadataReadParams{Ref: "h1:t1"}, &resp)
		var wireErr appwire.WireError
		if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeMethodNotFound {
			t.Fatalf("legacy peer metadata read error = %v, want MethodNotFound", err)
		}
		if !sawMetadataCall.Load() {
			t.Fatal("controller did not attempt evener/thread/metadata/read on legacy peer")
		}
		if got := threadReadCalls.Load(); got != 0 {
			t.Fatalf("legacy peer thread/read fallback calls = %d, want 0 (pre-SessionTools peers force daemon subscription on thread/read)", got)
		}
	})
}

func TestHubRPCThreadMetadataReadRemotePeerSkipsRelay(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	const id = "02wMz5Txv5aIxgf9yMeta3"
	const peerLocalRef = "local:" + id
	const controllerRef = "peer:" + id
	peerCfg, path := seedPastMetadataSession(t, id)

	var peerRelayReads atomic.Int32
	peerCfg.RelayHooks.BeforeReadThread = func() { peerRelayReads.Add(1) }

	daemon := daemonserver.NewServer(daemonserver.ServerConfig{})
	defer daemon.Close()
	identity, err := daemonserver.PrepareAppIdentityForRef("local", id, peerLocalRef, path)
	if err != nil {
		t.Fatal(err)
	}
	daemon.ReplaceAppIdentity(identity.WithBootGeneration("11"), nil)
	daemon.SetWorkingDir("/work/meta-preview")

	daemonSrv := httptest.NewServer(http.HandlerFunc(daemon.AppServer().ServeWebSocket))
	defer daemonSrv.Close()
	peerLocalSource := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
		return []appsource.LocalDaemonEntry{{
			Entry: rendezvous.Entry{
				Protocol:     appwire.ProtocolVersion,
				Endpoint:     daemonSrv.URL,
				SourceID:     "local",
				SessionID:    id,
				ThreadID:     id,
				WorkspaceRef: peerLocalRef,
				InstanceID:   id,
			},
			SessionID: id,
		}}
	}, daemonSrv.Client())
	peerSources := appsource.NewRegistry()
	peerSources.Add(peerLocalSource)

	peerHub := newHubAppServer(peerCfg, peerSources)
	defer peerHub.Shutdown(ctx)

	peerTransport, err := peerHub.NewInProcessTransport(ctx)
	if err != nil {
		t.Fatal(err)
	}
	peerClient := appwire.NewClient(peerTransport)
	peerClient.Start(ctx)
	defer peerClient.Close()
	if _, err := peerClient.Initialize(ctx, appwire.InitializeParams{}); err != nil {
		t.Fatal(err)
	}

	remoteSource := appsource.NewRemoteHubSource("peer", nil, func(context.Context, string) (*appwire.Client, error) {
		return peerClient, nil
	})
	controllerSources := appsource.NewRegistry()
	controllerSources.Add(remoteSource)
	controllerHub := newHubAppServer(hubcore.WebConfig{}, controllerSources)
	defer controllerHub.Shutdown(ctx)

	ctrlTransport, err := controllerHub.NewInProcessTransport(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ctrlClient := appwire.NewClient(ctrlTransport)
	ctrlClient.Start(ctx)
	defer ctrlClient.Close()
	if _, err := ctrlClient.Initialize(ctx, appwire.InitializeParams{}); err != nil {
		t.Fatal(err)
	}

	var resp appwire.ThreadReadResponse
	if err := ctrlClient.Request(ctx, appwire.MethodEvenerThreadMetadataRead, appwire.ThreadMetadataReadParams{Ref: controllerRef}, &resp); err != nil {
		t.Fatalf("controller evener/thread/metadata/read: %v", err)
	}
	if resp.Thread.ID != id {
		t.Fatalf("thread ID = %q, want %q", resp.Thread.ID, id)
	}
	if resp.Thread.Evener.Ref != controllerRef || resp.Thread.Source != remoteSource.ID() || resp.Thread.Evener.InstanceID != id {
		t.Fatalf("translated identity = %q/%q/%q, want %q/%q/%q", resp.Thread.Evener.Ref, resp.Thread.Source, resp.Thread.Evener.InstanceID, controllerRef, remoteSource.ID(), id)
	}
	checkMetadataSessionGit(t, resp.Thread)
	if len(resp.Thread.Turns) != 0 || len(resp.Overlay) != 0 || resp.Thread.Evener.Diagnostics != nil {
		t.Fatalf("leaked turns (%d), overlay (%d), or diagnostics (%+v)", len(resp.Thread.Turns), len(resp.Overlay), resp.Thread.Evener.Diagnostics)
	}
	if got := peerRelayReads.Load(); got != 0 {
		t.Fatalf("peer relay read attempts = %d, want 0 (peer must take direct snapshot path)", got)
	}
	if got := controllerHub.SubscriberCount(controllerRef); got != 0 {
		t.Fatalf("controller subscribers = %d, want 0", got)
	}
	if got := peerHub.SubscriberCount(peerLocalRef); got != 0 {
		t.Fatalf("peer subscribers = %d, want 0", got)
	}
	if got := daemon.AppServer().SubscriberCount(peerLocalRef); got != 0 {
		t.Fatalf("daemon subscribers = %d, want 0", got)
	}
	// The daemon has moved before its next metadata save. The old checkout
	// must not lend its identity to the new one.
	const movedCWD = "/work/another-checkout"
	daemon.SetWorkingDir(movedCWD)
	var moved appwire.ThreadReadResponse
	if err := ctrlClient.Request(ctx, appwire.MethodEvenerThreadMetadataRead, appwire.ThreadMetadataReadParams{Ref: controllerRef}, &moved); err != nil {
		t.Fatal(err)
	}
	if moved.Thread.CWD != movedCWD || moved.Thread.GitInfo != nil {
		t.Fatal("the remote read did not keep the new checkout separate from the saved one")
	}
}
