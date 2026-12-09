package hub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/appwire/appwiretest"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/acpbridge"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/rendezvous"
)

// 20 MiB per file and cumulatively, 8 attachment items, and 64 MiB of
// attachments in total. The total cap is reachable only by mixing images and
// files, since each individual cap sits below it.
func TestValidateAppWireInputFileCaps(t *testing.T) {
	t.Parallel()
	file := func(size int) appwire.InputItem {
		return appwire.InputItem{Type: "file", Name: "f.bin", Data: make([]byte, size)}
	}
	image := func(size int) appwire.InputItem {
		return appwire.InputItem{Type: "input_image", Name: "i.png", Data: make([]byte, size)}
	}
	accepts := []struct {
		name  string
		items []appwire.InputItem
	}{
		{"single file at cap", []appwire.InputItem{file(hubcore.SendMaxFileBytes)}},
		{"eight images at the image caps", func() []appwire.InputItem {
			items := make([]appwire.InputItem, hubcore.SendMaxImageItems)
			for i := range items {
				items[i] = image(hubcore.SendMaxImageBytes)
			}
			return items
		}()},
	}
	for _, tc := range accepts {
		t.Run("accepts "+tc.name, func(t *testing.T) {
			if err := validateAppWireInputItems(tc.items); err != nil {
				t.Fatalf("validateAppWireInputItems rejected %s: %v", tc.name, err)
			}
		})
	}
	rejects := []struct {
		name  string
		items []appwire.InputItem
	}{
		{"a file over the per-file cap", []appwire.InputItem{file(hubcore.SendMaxFileBytes + 1)}},
		{"cumulative files over the file cap", []appwire.InputItem{file(11 << 20), file(11 << 20)}},
		{"nine attachment items", func() []appwire.InputItem {
			items := make([]appwire.InputItem, hubcore.SendMaxAttachments+1)
			for i := range items {
				items[i] = file(1)
			}
			return items
		}()},
		{"attachment bytes over the total cap", append(func() []appwire.InputItem {
			items := make([]appwire.InputItem, hubcore.SendMaxImageItems-1)
			for i := range items {
				items[i] = image(hubcore.SendMaxImageBytes)
			}
			return items
		}(), file(hubcore.SendMaxFileBytes))},
	}
	for _, tc := range rejects {
		t.Run("rejects "+tc.name, func(t *testing.T) {
			if err := validateAppWireInputItems(tc.items); err == nil {
				t.Fatalf("validateAppWireInputItems accepted %s", tc.name)
			}
		})
	}
}

// TestValidateAppWireInputCountsExistingAttachments pins that the ids a
// mutation would consume count toward the attachment ceiling alongside the new
// items: six already-attached images plus three files exceeds eight, while six
// plus two fits.
func TestValidateAppWireInputCountsExistingAttachments(t *testing.T) {
	t.Parallel()
	file := func() appwire.InputItem {
		return appwire.InputItem{Type: "file", Name: "f.bin", Data: []byte("x")}
	}
	threeFiles := []appwire.InputItem{file(), file(), file()}
	if err := validateAppWireInputItemsWithExisting(threeFiles, 6); err == nil {
		t.Fatal("validateAppWireInputItemsWithExisting accepted six existing plus three file items (nine attachments)")
	}
	if err := validateAppWireInputItemsWithExisting(threeFiles[:2], 6); err != nil {
		t.Fatalf("validateAppWireInputItemsWithExisting rejected six existing plus two file items (eight attachments): %v", err)
	}
}

// fileInputStubSource is a registered source that answers only what thread/start
// routing asks of it: its id, and whether the attached peer takes files. The
// embedded nil Source keeps every other call a panic, so a test that reaches one
// fails instead of silently forwarding.
type fileInputStubSource struct {
	appsource.Source
	id        string
	fileInput bool
}

func (s *fileInputStubSource) ID() string { return s.id }

func (s *fileInputStubSource) FileInputSupportedIfAttached() bool { return s.fileInput }

func TestFileInputRouteThreadStartGatesRemoteBeforeForwarding(t *testing.T) {
	t.Parallel()
	fileItems := []appwire.InputItem{{Type: "file", Name: "a.bin", Data: []byte("a")}}
	for _, supported := range []bool{true, false} {
		t.Run(map[bool]string{true: "supported", false: "unsupported"}[supported], func(t *testing.T) {
			registry := appsource.NewRegistry()
			registry.Add(&fileInputStubSource{id: "h1", fileInput: supported})
			source, forwarded, err := routeThreadStart(t.Context(), registry, appwire.ThreadStartParams{
				Source: "h1",
				Input:  fileItems,
			})
			if !supported {
				wire, ok := wireErrorFromError(err)
				if !ok || wire.Code != appwire.CodeInvalidParams {
					t.Fatalf("unsupported remote file start = %v, want invalid params", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("supported remote file start: %v", err)
			}
			if source == nil || forwarded.Source != "h1" {
				t.Fatalf("routed (%v, %+v), want the h1 source with its normalized ref", source, forwarded)
			}
		})
	}

	// A source that cannot prove its attached peer takes files fails closed: an
	// older hub behind this one must not receive an attachment it cannot accept.
	t.Run("unprovable", func(t *testing.T) {
		registry := appsource.NewRegistry()
		registry.Add(&recordingStartSource{scriptedAppSource: &scriptedAppSource{id: "h1"}})
		if _, _, err := routeThreadStart(t.Context(), registry, appwire.ThreadStartParams{Source: "h1", Input: fileItems}); err == nil {
			t.Fatal("a source that cannot prove file support accepted a file start")
		}
	})
}

func TestFileInputRouteThreadStartRejectsNonEvenerHarness(t *testing.T) {
	t.Parallel()
	_, _, err := routeThreadStart(t.Context(), appsource.NewRegistry(), appwire.ThreadStartParams{
		Harness: "codex",
		Input:   []appwire.InputItem{{Type: "file", Name: "a.bin", Data: []byte("a")}},
	})
	wire, ok := wireErrorFromError(err)
	if !ok || wire.Code != appwire.CodeInvalidParams {
		t.Fatalf("non-Evener harness file start = %v, want invalid params", err)
	}
}

// harnessNamedFileInputSource is a registered remote source that advertises
// file input and records any start it receives, so a refusal is distinguishable
// from a forward.
type harnessNamedFileInputSource struct {
	*recordingStartSource
}

func (s *harnessNamedFileInputSource) FileInputSupportedIfAttached() bool { return true }

// Neither a text start nor an attachment can route through a runtime ID.
func TestFileInputHarnessNamingRegisteredSourceStaysRefused(t *testing.T) {
	t.Parallel()
	refusal := func(t *testing.T, input []appwire.InputItem) error {
		t.Helper()
		registry := appsource.NewRegistry()
		source := &harnessNamedFileInputSource{recordingStartSource: &recordingStartSource{
			scriptedAppSource: &scriptedAppSource{id: "h1"},
		}}
		registry.Add(source)
		_, err := hubThreadStart(t.Context(), hubcore.WebConfig{}, registry, appwire.ThreadStartParams{Harness: "h1", Input: input})
		if err == nil {
			t.Fatalf("harness naming the registered source routed (%d files)", len(input))
		}
		if source.startCalls != 0 {
			t.Fatalf("harness naming the registered source forwarded (%d StartThread calls)", source.startCalls)
		}
		return err
	}

	fileless := refusal(t, nil)
	withFile := refusal(t, []appwire.InputItem{{Type: "file", Name: "a.bin", Data: []byte("a")}})
	if !errors.Is(fileless, errSpawnerNotConfigured) {
		t.Fatalf("fileless start must stay local: %v", fileless)
	}
	assertWireCode(t, withFile, appwire.CodeInvalidParams)
}

// A host's file-input support is live-only: the retained record of an attached
// row must not answer it for the host's later offline rows, so a client knows
// the capability is unknown rather than supported.
func TestFileInputHostRowRetentionStaysUnknownOffline(t *testing.T) {
	t.Parallel()
	state := newHostAttachState()
	row := appwire.HostRow{Name: "h1", Attached: true}
	supported := true
	row.FileInput = &supported
	state.recordKnown(row, hostFactsValidity{handshake: true}, 1)
	offline := appwire.HostRow{Name: "h1"}
	state.apply(&offline, 1)
	if offline.FileInput != nil {
		t.Fatalf("offline row FileInput = %v, want unknown", *offline.FileInput)
	}
}

// appThreadLifecycleScratchFixture seeds one saved session whose recorded meta
// names a scratch tree on disk, the same shape a turn-1 upload leaves behind.
func appThreadLifecycleScratchFixture(t *testing.T) (hubcore.WebConfig, string, string) {
	t.Helper()
	root := t.TempDir()
	base := t.TempDir()
	proj := filepath.Join(root, "projects", "project-start-0000000000")
	sessionID := "02wMz5Txv1C3Hut0M8GCeB"
	if err := os.MkdirAll(filepath.Join(proj, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := schema.SaveSessionMeta(proj, schema.SessionMeta{
		ID: sessionID, UpdatedAt: time.Now(), OriginalPrompt: "started session",
		EnvInfo:        schema.EnvironmentInfo{WorkingDir: t.TempDir()},
		ScratchTempDir: base,
	}); err != nil {
		t.Fatal(err)
	}
	scratch := scratchTreePath(base, sessionID, sessionID)
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := hubcore.WebConfig{Past: newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))}
	return cfg, sessionID, scratch
}

// The initial turn can eagerly create scratch for an unsandboxed upload. The
// start response must announce the directory the doc route then serves, not the
// empty one the pre-turn read answered.
func TestAppThreadLifecycleRestampsScratchDirAfterInitialTurn(t *testing.T) {
	t.Parallel()
	cfg, sessionID, scratch := appThreadLifecycleScratchFixture(t)
	stale := appwire.Thread{ID: sessionID, SessionID: sessionID, Evener: appwire.EvenerThread{Ref: "local:" + sessionID}}
	restamped := restampStartedThreadScratch(cfg, stale)
	if restamped.Evener.ScratchDir != scratch {
		t.Fatalf("ScratchDir = %q, want %q", restamped.Evener.ScratchDir, scratch)
	}
	target := filepath.Join(scratch, "upload.txt")
	if err := os.WriteFile(target, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	root, abs, contained, ok := scratchDocTarget(t.Context(), cfg, sessionID, target)
	if !ok || !contained || root != scratch || abs != target {
		t.Fatalf("doc target = (%q, %q, %v, %v), want (%q, %q, true, true)", root, abs, contained, ok, scratch, target)
	}
}

// TestHubRPCThreadStartWithFileDeliversInitialTurnAndServesScratchDoc exercises
// a file-bearing thread/start end to end through the hub RPC handler: the file
// reaches the daemon's initial turn, the start response restamps the scratch
// directory provisioned during that turn, and /doc/file serves the uploaded bytes.
func TestHubRPCThreadStartWithFileDeliversInitialTurnAndServesScratchDoc(t *testing.T) {
	const sessionID = "033snFBSHFr78ZbQQMAf99"
	root := t.TempDir()
	scratchBase := t.TempDir()
	workDir := t.TempDir()
	proj := filepath.Join(root, "projects", "project-file-start-0000000000")
	if err := os.MkdirAll(filepath.Join(proj, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Pre-turn session meta has no ScratchTempDir yet (unsandboxed fresh start).
	if err := schema.SaveSessionMeta(proj, schema.SessionMeta{
		ID:             sessionID,
		UpdatedAt:      time.Now(),
		OriginalPrompt: "starting with file",
		EnvInfo:        schema.EnvironmentInfo{WorkingDir: workDir},
	}); err != nil {
		t.Fatal(err)
	}

	wantBytes := []byte("col,val\nalpha,42\n")
	wantScratch := scratchTreePath(scratchBase, sessionID, sessionID)

	daemon := appserver.NewServer(appserver.ServerConfig{ServerName: "daemon", SourceID: "local"})
	appserver.HandleTyped(daemon.Router(), appwire.MethodThreadRead, func(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		return appwire.ThreadReadResponse{Thread: appwire.Thread{
			ID:        sessionID,
			SessionID: sessionID,
			CWD:       workDir,
			Source:    "local",
			Evener: appwire.EvenerThread{
				Ref:          params.Ref,
				Capabilities: appwire.ThreadCapabilities{Send: true, FileInput: true},
			},
		}}, nil
	})
	appserver.HandleTyped(daemon.Router(), appwire.MethodThreadList, func(context.Context, appwire.ThreadListParams) (appwire.ThreadListResponse, error) {
		return appwire.ThreadListResponse{Data: []appwire.Thread{{
			ID:        sessionID,
			SessionID: sessionID,
			Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
		}}}, nil
	})
	receivedInputCh := make(chan []appwire.InputItem, 1)
	appserver.HandleTyped(daemon.Router(), appwire.MethodTurnStart, func(_ context.Context, params appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
		copied := append([]appwire.InputItem(nil), params.Input...)
		select {
		case receivedInputCh <- copied:
		default:
		}
		// Simulate the daemon eagerly provisioning session scratch and materializing
		// the uploaded file under <scratch>/uploads/<name> during turn 1.
		uploadsDir := filepath.Join(wantScratch, "uploads")
		if err := os.MkdirAll(uploadsDir, 0o700); err != nil {
			return appwire.TurnStartResponse{}, err
		}
		for _, item := range params.Input {
			if item.Type != "file" {
				continue
			}
			if err := os.WriteFile(filepath.Join(uploadsDir, item.Name), item.Data, 0o600); err != nil {
				return appwire.TurnStartResponse{}, err
			}
		}
		if err := schema.SaveSessionMeta(proj, schema.SessionMeta{
			ID:             sessionID,
			UpdatedAt:      time.Now(),
			OriginalPrompt: "starting with file",
			EnvInfo:        schema.EnvironmentInfo{WorkingDir: workDir},
			ScratchTempDir: scratchBase,
		}); err != nil {
			return appwire.TurnStartResponse{}, err
		}
		return appwire.TurnStartResponse{Turn: appwire.Turn{ID: "turn_1"}}, nil
	})

	daemonHTTP := httptest.NewServer(http.HandlerFunc(daemon.ServeWebSocket))
	defer daemonHTTP.Close()

	runDir := t.TempDir()
	entry := rendezvous.Entry{
		PID:       os.Getpid(),
		Protocol:  appwire.ProtocolVersion,
		Endpoint:  "ws" + strings.TrimPrefix(daemonHTTP.URL, "http"),
		SourceID:  "local",
		ThreadID:  sessionID,
		SessionID: sessionID,
	}
	spawner := &fakeRPCSpawner{spawn: func(context.Context, hubcore.SpawnRequest) (rendezvous.Entry, error) {
		writeRendezvous(t, runDir, entry)
		return entry, nil
	}}
	roster := hubcore.NewRoster(runDir, &hubcore.StatusProber{})
	cfg := testWebConfig(t, hubcore.WebConfig{
		RunDir:  runDir,
		Roster:  roster,
		Spawner: spawner,
		Past:    newRebuiltPastIndex(t, filepath.Join(root, "projects", "*")),
	})
	hub, web := newHubRPCTestServerWithWeb(t, cfg)
	defer hub.Close()

	client := dialHubRPC(t, hub)
	defer client.Close()
	mustInitializeHubClient(t, client)

	resp, err := appwiretest.ThreadStart(context.Background(), client, appwire.ThreadStartParams{
		Model: "openai/gpt-5",
		CWD:   workDir,
		Input: []appwire.InputItem{
			{Type: "text", Text: "inspect [file 1]"},
			{Type: "file", Name: "report.csv", MediaType: "text/csv", Data: wantBytes, Metadata: map[string]string{"marker": "1"}},
		},
	})
	if err != nil {
		t.Fatalf("ThreadStart with file: %v", err)
	}

	var receivedInput []appwire.InputItem
	select {
	case receivedInput = <-receivedInputCh:
	default:
		t.Fatal("initial turn handler was never invoked")
	}
	var gotFile *appwire.InputItem
	for i := range receivedInput {
		if receivedInput[i].Type == "file" {
			gotFile = &receivedInput[i]
			break
		}
	}
	if gotFile == nil {
		t.Fatalf("initial turn input %+v dropped the attached file", receivedInput)
	}
	if gotFile.Name != "report.csv" || !bytes.Equal(gotFile.Data, wantBytes) {
		t.Fatalf("initial turn file = (%q, %q), want (%q, %q)", gotFile.Name, gotFile.Data, "report.csv", wantBytes)
	}
	if resp.Thread.Evener.ScratchDir != wantScratch {
		t.Fatalf("thread/start response ScratchDir = %q, want %q", resp.Thread.Evener.ScratchDir, wantScratch)
	}

	uploadedPath := filepath.Join(resp.Thread.Evener.ScratchDir, "uploads", "report.csv")
	rec := docRawRequest(t, web, sessionID, uploadedPath)
	if rec.Code != http.StatusOK {
		t.Fatalf("/doc/file for %q returned %d body=%q", uploadedPath, rec.Code, rec.Body.String())
	}
	if !bytes.Equal(rec.Body.Bytes(), wantBytes) {
		t.Fatalf("/doc/file body = %q, want %q", rec.Body.Bytes(), wantBytes)
	}
}

// TestHubRPCThreadStartRejectsInvalidFileItemBeforeSpawning pins that a
// file-bearing thread/start with malformed file fields (omitted name, forbidden
// path) fails with InvalidParams before spawning a daemon or creating a session.
func TestHubRPCThreadStartRejectsInvalidFileItemBeforeSpawning(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		item appwire.InputItem
	}{
		{"missing name", appwire.InputItem{Type: "file", MediaType: "text/csv", Data: []byte("a,b\n")}},
		{"populated path", appwire.InputItem{Type: "file", Name: "a.csv", Path: "/etc/passwd", Data: []byte("a,b\n")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			workDir := t.TempDir()
			var spawnCalls atomic.Int32
			spawner := &fakeRPCSpawner{spawn: func(context.Context, hubcore.SpawnRequest) (rendezvous.Entry, error) {
				spawnCalls.Add(1)
				return rendezvous.Entry{}, nil
			}}
			cfg := testWebConfig(t, hubcore.WebConfig{
				RunDir:  t.TempDir(),
				Spawner: spawner,
			})
			hub := newHubRPCTestServer(t, cfg)
			defer hub.Close()

			client := dialHubRPC(t, hub)
			defer client.Close()
			mustInitializeHubClient(t, client)

			_, err := appwiretest.ThreadStart(context.Background(), client, appwire.ThreadStartParams{
				Model: "openai/gpt-5",
				CWD:   workDir,
				Input: []appwire.InputItem{
					{Type: "text", Text: "inspect file"},
					tc.item,
				},
			})
			if err == nil {
				t.Fatalf("ThreadStart(%s) succeeded, want InvalidParams", tc.name)
			}
			var wireErr appwire.WireError
			if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeInvalidParams {
				t.Fatalf("ThreadStart(%s) err = %v, want InvalidParams", tc.name, err)
			}
			if got := spawnCalls.Load(); got != 0 {
				t.Fatalf("ThreadStart(%s) spawned %d daemon(s), want 0", tc.name, got)
			}
		})
	}
}

// TestRemoteBridgeMutationStatusReturnsCommittedReceiptWhileUploadRuns pins the
// shared SSH bridge path: when a peer hub running concurrentForwardedRequest
// handles a file upload inline on the bridge connection's serial worker, a
// reconnect evener/mutation/status over that same bridge still returns its
// committed receipt immediately without waiting for the upload handler to exit.
func TestRemoteBridgeMutationStatusReturnsCommittedReceiptWhileUploadRuns(t *testing.T) {
	t.Parallel()
	peer := appserver.NewServer(appserver.ServerConfig{
		ServerName:        "peer-hub",
		SourceID:          "local",
		ConcurrentRequest: concurrentForwardedRequest,
	})
	uploadEntered := make(chan struct{}, 1)
	uploadRelease := make(chan struct{})
	t.Cleanup(func() { close(uploadRelease) })
	appserver.HandleTyped(peer.Router(), appwire.MethodTurnStart, func(_ context.Context, _ appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
		uploadEntered <- struct{}{}
		<-uploadRelease
		return appwire.TurnStartResponse{Turn: appwire.Turn{ID: "turn_bridge_upload"}}, nil
	})
	appserver.HandleTyped(peer.Router(), appwire.MethodEvenerMutationStatus, func(_ context.Context, params appwire.MutationStatusParams) (appwire.MutationStatusResponse, error) {
		return appwire.MutationStatusResponse{
			Receipts: []appwire.MutationReceipt{{
				ClientMutationID: params.ClientMutationIDs[0],
				Disposition:      appwire.MutationDispositionApplied,
				ThreadID:         "th_remote",
				ProjectionState:  appwire.MutationProjectionReflected,
			}},
		}, nil
	})

	peerHTTP := httptest.NewServer(http.HandlerFunc(peer.ServeWebSocket))
	defer peerHTTP.Close()
	bridgeClient := dialHubRPC(t, peerHTTP)
	defer bridgeClient.Close()
	mustInitializeHubClient(t, bridgeClient)
	source := appsource.NewRemoteHubSource("h1", nil, func(context.Context, string) (*appwire.Client, error) {
		return bridgeClient, nil
	})

	uploadDone := make(chan error, 1)
	go func() {
		_, err := bridgeClient.TurnStart(t.Context(), appwire.TurnStartParams{
			Ref:                "local:th_remote",
			ClientMutationID:   "cm_bridge_1",
			ExpectedInstanceID: "inst_remote",
			Input:              []appwire.InputItem{{Type: "file", Name: "report.csv", MediaType: "text/csv", Data: []byte("a,b\n1,2\n")}},
		})
		uploadDone <- err
	}()
	select {
	case <-uploadEntered:
	case err := <-uploadDone:
		t.Fatalf("upload returned before entering peer handler: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for peer upload handler to start")
	}

	statusDone := make(chan appwire.MutationStatusResponse, 1)
	statusErr := make(chan error, 1)
	go func() {
		resp, err := source.MutationStatus(t.Context(), appwire.MutationStatusParams{
			Ref:               "h1:th_remote",
			ClientMutationIDs: []string{"cm_bridge_1"},
		})
		if err != nil {
			statusErr <- err
			return
		}
		statusDone <- resp
	}()
	select {
	case err := <-statusErr:
		t.Fatalf("MutationStatus over shared bridge failed while upload was in flight: %v", err)
	case resp := <-statusDone:
		if len(resp.Receipts) != 1 || resp.Receipts[0].ClientMutationID != "cm_bridge_1" || resp.Receipts[0].Disposition != appwire.MutationDispositionApplied {
			t.Fatalf("MutationStatus receipts = %+v, want applied receipt for cm_bridge_1", resp.Receipts)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("MutationStatus stalled behind inline upload over shared SSH bridge")
	}

	uploadRelease <- struct{}{}
	select {
	case err := <-uploadDone:
		if err != nil {
			t.Fatalf("upload failed after release: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for upload completion after release")
	}
}

// writeColdMutationSession persists a saved session whose mutation journal is
// the module's own strict format: a terminal applied record with a hashed
// payload. A cold status query answers from it with no daemon and no spawn.
func writeColdMutationSession(t *testing.T, stateDir, sessionID, clientMutationID string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(stateDir, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{
		ID: sessionID, UpdatedAt: time.Now(), OriginalPrompt: "cold session",
		EnvInfo: schema.EnvironmentInfo{WorkingDir: t.TempDir()},
	}); err != nil {
		t.Fatal(err)
	}
	payload := json.RawMessage(`{"k":"v"}`)
	sum := sha256.Sum256(payload)
	journal := map[string]any{
		clientMutationID: map[string]any{
			"client_mutation_id": clientMutationID,
			"method":             "turn/start",
			"payload":            payload,
			"payload_hash":       hex.EncodeToString(sum[:]),
			"operation_state":    "applied",
			"execution_state":    "accepted",
			"projection_state":   "pending",
			"attempt_generation": 1,
			"stable_turn_id":     "turn_cold",
		},
	}
	snapshot := map[string]any{
		"version":                   1,
		"session_id":                sessionID,
		"accepted_turns":            1,
		"journal":                   journal,
		"input_queue":               []any{},
		"queue_revision":            0,
		"next_turn_sequence":        0,
		"budget_reservations":       map[string]any{},
		"pending_executions":        map[string]any{},
		"next_queue_entry_sequence": 0,
	}
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(stateDir, "mutations"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "mutations", sessionID+".json"), encoded, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestMutationStatusColdLocalSessionReadsPersistedJournal(t *testing.T) {
	t.Parallel()
	t.Run("native", testColdNativeMutationStatus)
	t.Run("ACP", func(t *testing.T) { testColdACPMutationStatus(t, true) })
	t.Run("unindexed ACP", func(t *testing.T) { testColdACPMutationStatus(t, false) })
}

func testColdNativeMutationStatus(t *testing.T) {
	sessionID := "02wMz5Txv1C3Hut0M8GCeB"
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-cold-0000000000")
	writeColdMutationSession(t, stateDir, sessionID, "cm_cold")
	cfg := hubcore.WebConfig{Past: newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))}
	registry := appsource.NewRegistry()
	registry.Add(appsource.NewLocalDaemonSource("local", func() []rendezvous.Entry {
		return nil
	}, nil))

	resp, err := hubMutationStatus(t.Context(), cfg, registry, appwire.MutationStatusParams{
		Ref:               "local:" + sessionID,
		ClientMutationIDs: []string{"cm_cold", "cm_unknown"},
	})
	if err != nil {
		t.Fatalf("hubMutationStatus: %v", err)
	}
	if len(resp.Receipts) != 1 || resp.Receipts[0].ClientMutationID != "cm_cold" {
		t.Fatalf("receipts = %+v, want exactly cm_cold", resp.Receipts)
	}

	// A cold store that knows none of the named ids answers with an empty
	// array, not null.
	empty, err := hubMutationStatus(t.Context(), cfg, registry, appwire.MutationStatusParams{
		Ref:               "local:" + sessionID,
		ClientMutationIDs: []string{"cm_unknown"},
	})
	if err != nil {
		t.Fatalf("hubMutationStatus(unknown id): %v", err)
	}
	encodedEmpty, err := json.Marshal(empty)
	if err != nil {
		t.Fatalf("marshal empty mutation status: %v", err)
	}
	if got, want := string(encodedEmpty), `{"receipts":[]}`; got != want {
		t.Fatalf("empty mutation status = %s, want %s", got, want)
	}
}

func testColdACPMutationStatus(t *testing.T, indexed bool) {
	cfg, id, cwd := savedACPThread(t)
	entry, _ := cfg.Past.Find(id)
	store, err := acpbridge.Open(entry.StateDir, id, "fixture", cwd)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Interrupt("idle-stop", ""); !errors.Is(err, acpbridge.ErrConflict) {
		t.Fatalf("idle Stop: %v", err)
	}
	send, _, err := store.Begin("send", "awaiting reply", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Interrupt("stop", send.TurnID); err != nil {
		t.Fatal(err)
	}
	// Leave an active admission that an owner would recover on open.
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	marker := acpMarkerPath(t, cfg, id)
	readFile := func(path string) []byte {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	journal, history := readFile(marker), readFile(store.TranscriptPath())
	spawner := &recordingSpawner{}
	cfg.Spawner = spawner
	if !indexed {
		cfg.Past = hubcore.NewPastIndex("")
	}
	hub := newHubRPCTestServer(t, cfg)
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)
	query := func(ids ...string) (appwire.MutationStatusResponse, error) {
		var response appwire.MutationStatusResponse
		err := client.Request(t.Context(), appwire.MethodEvenerMutationStatus, appwire.MutationStatusParams{Ref: localAppRef(id), ClientMutationIDs: ids}, &response)
		return response, err
	}
	got, err := query("stop", "unknown", "send", "idle-stop", "stop")
	var want []appwire.MutationReceipt
	for _, key := range []string{"stop", "send", "stop"} {
		want = append(want, appwire.MutationReceipt{ClientMutationID: key, ThreadID: id, InstanceID: id, TurnID: send.TurnID, Disposition: appwire.MutationDispositionReplayed, ProjectionState: appwire.MutationProjectionReflected})
	}
	if err != nil || !reflect.DeepEqual(got.Receipts, want) {
		t.Errorf("cold receipts = %+v, want %+v; err=%v", got.Receipts, want, err)
	}
	if empty, err := query("unknown", "idle-stop"); err != nil || empty.Receipts == nil || len(empty.Receipts) != 0 {
		t.Errorf("unknown or rejected receipts = %+v; err=%v", empty, err)
	}
	if !bytes.Equal(journal, readFile(marker)) || !bytes.Equal(history, readFile(store.TranscriptPath())) {
		t.Error("status changed the archived journal or transcript")
	}
	if err := os.WriteFile(marker, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = query("send")
	assertWireCode(t, err, appwire.CodeInternalError)
	if len(spawner.Spawns())+len(spawner.Resumes()) != 0 {
		t.Error("cold mutation status launched an owner")
	}
}

// A ref can outlive the session it names: Clear answers with the workspace ref
// the client already holds while the replacement session has a new id. A
// reconnecting client that passes that ref together with the replacement's
// threadId must settle against the replacement's journal — the receipts it was
// actually sent — not the pre-Clear session's journal the ref still names.
func TestMutationStatusColdReplacementThreadIDReadsReplacementJournal(t *testing.T) {
	t.Parallel()
	const originalID = "02wMz5Txv1C3Hut0M8GCeB"
	const replacementID = "02wMz5Txv1C3Hut0M8GCeC"
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-cold-0000000001")
	writeColdMutationSession(t, stateDir, originalID, "cm_before_clear")
	writeColdMutationSession(t, stateDir, replacementID, "cm_after_clear")
	cfg := hubcore.WebConfig{Past: newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))}
	registry := appsource.NewRegistry()
	registry.Add(appsource.NewLocalDaemonSource("local", func() []rendezvous.Entry {
		return nil
	}, nil))

	resp, err := hubMutationStatus(t.Context(), cfg, registry, appwire.MutationStatusParams{
		Ref:               "local:" + originalID,
		ThreadID:          replacementID,
		ClientMutationIDs: []string{"cm_after_clear", "cm_before_clear"},
	})
	if err != nil {
		t.Fatalf("hubMutationStatus: %v", err)
	}
	if len(resp.Receipts) != 1 || resp.Receipts[0].ClientMutationID != "cm_after_clear" {
		t.Fatalf("receipts = %+v, want exactly the replacement session's cm_after_clear", resp.Receipts)
	}
	if resp.Receipts[0].ThreadID != replacementID {
		t.Fatalf("receipt threadId = %q, want the replacement session %q", resp.Receipts[0].ThreadID, replacementID)
	}
}

// When a cold post-thread/clear session is queried by its stable workspace ref
// alone (empty ThreadID), hubMutationStatus must resolve the alias to the
// replacement session rather than reading the pre-clear session's journal and
// returning empty receipts as a false proof of absence.
func TestMutationStatusColdBareRefResolvesReplacementAlias(t *testing.T) {
	t.Parallel()
	const originalID = "02wMz5Txv1C3Hut0M8GCeB"
	const replacementID = "02wMz5Txv1C3Hut0M8GCeC"

	t.Run("resume_locks_redirect", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		stateDir := filepath.Join(root, "projects", "project-cold-0000000002")
		writeColdMutationSession(t, stateDir, originalID, "cm_before_clear")
		writeColdMutationSession(t, stateDir, replacementID, "cm_after_clear")
		locks := hubcore.NewResumeLocks()
		recordResumeRedirect(t, locks, originalID, replacementID)
		cfg := hubcore.WebConfig{
			Past:        newRebuiltPastIndex(t, filepath.Join(root, "projects", "*")),
			ResumeLocks: locks,
		}
		registry := appsource.NewRegistry()
		registry.Add(appsource.NewLocalDaemonSource("local", func() []rendezvous.Entry {
			return nil
		}, nil))

		resp, err := hubMutationStatus(t.Context(), cfg, registry, appwire.MutationStatusParams{
			Ref:               "local:" + originalID,
			ClientMutationIDs: []string{"cm_after_clear", "cm_before_clear"},
		})
		if err != nil {
			t.Fatalf("hubMutationStatus: %v", err)
		}
		if len(resp.Receipts) != 1 || resp.Receipts[0].ClientMutationID != "cm_after_clear" {
			t.Fatalf("receipts = %+v, want cm_after_clear from replacement session", resp.Receipts)
		}
		if resp.Receipts[0].ThreadID != replacementID {
			t.Fatalf("receipt threadId = %q, want %q", resp.Receipts[0].ThreadID, replacementID)
		}

		adapter := newHubScheduleAdapter(cfg, registry, nil, nil, nil)
		res, found, err := adapter.LookupTurn(t.Context(), "local:"+originalID, "cm_after_clear")
		if err != nil || !found || res.TurnID != "turn_cold" || res.SessionID != replacementID {
			t.Fatalf("LookupTurn = (%+v, found=%v, err=%v), want turn_cold on %s", res, found, err, replacementID)
		}
	})

	t.Run("exited_rendezvous_alias_marker", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		stateDir := filepath.Join(root, "projects", "project-cold-0000000003")
		runDir := t.TempDir()
		writeColdMutationSession(t, stateDir, originalID, "cm_before_clear")
		writeColdMutationSession(t, stateDir, replacementID, "cm_after_clear")
		writeRendezvous(t, runDir, rendezvous.Entry{
			PID:          999999,
			SessionID:    replacementID,
			ThreadID:     replacementID,
			WorkspaceRef: "local:" + originalID,
			StateDir:     stateDir,
			Protocol:     appwire.ProtocolVersion,
			Endpoint:     "ws://127.0.0.1:1/rpc",
		})
		cfg := hubcore.WebConfig{
			RunDir:      runDir,
			Past:        newRebuiltPastIndex(t, filepath.Join(root, "projects", "*")),
			ResumeLocks: hubcore.NewResumeLocks(),
		}
		registry := appsource.NewRegistry()
		registry.Add(appsource.NewLocalDaemonSource("local", func() []rendezvous.Entry {
			return nil
		}, nil))

		resp, err := hubMutationStatus(t.Context(), cfg, registry, appwire.MutationStatusParams{
			Ref:               "local:" + originalID,
			ClientMutationIDs: []string{"cm_after_clear"},
		})
		if err != nil {
			t.Fatalf("hubMutationStatus: %v", err)
		}
		if len(resp.Receipts) != 1 || resp.Receipts[0].ClientMutationID != "cm_after_clear" {
			t.Fatalf("receipts = %+v, want cm_after_clear from replacement session", resp.Receipts)
		}
	})

	t.Run("unreadable_resolved_entry_errors_instead_of_empty_receipts", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		stateDir := filepath.Join(root, "projects", "project-cold-0000000004")
		writeColdMutationSession(t, stateDir, originalID, "cm_before_clear")
		// Replacement session has corrupt/unreadable metadata so Past.Find misses
		// and ConfirmAbsent is false; hubMutationStatus must return an error,
		// not fall back to originalID's empty receipts.
		metaDir := filepath.Join(stateDir, "sessions")
		if err := os.MkdirAll(metaDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(metaDir, replacementID+".meta.json"), []byte("{not json"), 0o600); err != nil {
			t.Fatal(err)
		}
		locks := hubcore.NewResumeLocks()
		recordResumeRedirect(t, locks, originalID, replacementID)
		cfg := hubcore.WebConfig{
			Past:        newRebuiltPastIndex(t, filepath.Join(root, "projects", "*")),
			ResumeLocks: locks,
		}
		registry := appsource.NewRegistry()
		registry.Add(appsource.NewLocalDaemonSource("local", func() []rendezvous.Entry {
			return nil
		}, nil))

		_, err := hubMutationStatus(t.Context(), cfg, registry, appwire.MutationStatusParams{
			Ref:               "local:" + originalID,
			ClientMutationIDs: []string{"cm_after_clear"},
		})
		if err == nil {
			t.Fatal("hubMutationStatus succeeded with empty receipts when resolved replacement session metadata was unreadable, want error")
		}
	})
}
