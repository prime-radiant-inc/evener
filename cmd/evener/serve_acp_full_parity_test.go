//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	acp "github.com/coder/acp-go-sdk"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/acpbridge"
	"primeradiant.com/evener/internal/acpprofile"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/internal/reviewmcp"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/server"
)

func TestValidateACPLaunchFullModeFlags(t *testing.T) {
	t.Parallel()
	newServeFlagSet := func(args []string) *flag.FlagSet {
		t.Helper()
		fs := flag.NewFlagSet("serve", flag.ContinueOnError)
		_ = registerLaunchFlags(fs)
		fs.String("acp-harness", "", "")
		var opts []string
		fs.Func("acp-config-option", "", func(v string) error { opts = append(opts, v); return nil })
		fs.String("addr", "127.0.0.1:9131", "")
		fs.String("run-dir", "", "")
		fs.Int("app-replay-size", 0, "")
		fs.Bool("non-interactive", false, "")
		fs.Bool("manager", false, "")
		fs.Bool("project-manager", false, "")
		fs.Bool("session-spawning", false, "")
		fs.Bool("peer-messaging", false, "")
		fs.String("plugin-root", "", "")
		fs.String("agents-doc", "", "")
		fs.Func("model-fallback", "", func(string) error { return nil })
		fs.Duration("daemon-idle-timeout", 0, "")
		if err := fs.Parse(args); err != nil {
			t.Fatalf("parse %v: %v", args, err)
		}
		return fs
	}

	fullAllowed := [][]string{
		{"--acp-harness=claude", "--sandbox=workspace-write", "--sandbox-net=off"},
		{"--acp-harness=claude", "--disable-memory"},
		{"--acp-harness=claude", "--skills-dir=/tmp/skills"},
		{"--acp-harness=claude", "--plugin-dir=/tmp/p", "--enabled-plugins=foo", "--plugin-root=/tmp/pr"},
		{"--acp-harness=claude", "--mcp=ext:/bin/true", "--mcp-config=/tmp/mcp.json"},
		{"--acp-harness=claude", "--trust-project-mcp"},
		{"--acp-harness=claude", "--system-prompt=/tmp/sys.md", "--system-prompt-append=/tmp/app.md", "--agents-doc=/tmp/AGENTS.md", "--agent=explorer"},
		{"--acp-harness=claude", "--non-interactive", "--manager"},
		{"--acp-harness=claude", "--project-manager"},
		{"--acp-harness=claude", "--preload-tool=grep", "--code-mode", "--tool-mode=hybrid"},
		{"--acp-harness=claude", "--commit-provenance=off"},
	}
	for _, args := range fullAllowed {
		fs := newServeFlagSet(args)
		if err := validateACPLaunch(fs, true); err != nil {
			t.Errorf("validateACPLaunch(%v, full=true) = %v, want nil", args, err)
		}
		if err := validateACPLaunch(fs, false); err == nil {
			t.Errorf("validateACPLaunch(%v, full=false) = nil, want error", args)
		}
	}

	alwaysRejected := [][]string{
		{"--acp-harness=claude", "--model=openai/gpt-5"},
		{"--acp-harness=claude", "--reasoning-effort=high"},
		{"--acp-harness=claude", "--max-rounds=5"},
		{"--acp-harness=claude", "--context-strategy=session-log"},
		{"--acp-harness=claude", "--code-llm-model=openai/gpt-5"},
		{"--acp-harness=claude", "--share-task-store"},
		{"--acp-harness=claude", "--session-spawning"},
	}
	for _, args := range alwaysRejected {
		fs := newServeFlagSet(args)
		if err := validateACPLaunch(fs, true); err == nil {
			t.Errorf("validateACPLaunch(%v, full=true) = nil, want error", args)
		}
		if err := validateACPLaunch(fs, false); err == nil {
			t.Errorf("validateACPLaunch(%v, full=false) = nil, want error", args)
		}
	}
}

func TestPiFullAdapterRejectsUnsupportedVersion(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	oldPi := filepath.Join(dir, "pi-old")
	writeExecutable(t, oldPi, "#!/bin/sh\necho 'pi 0.9.8'\n")
	newPi := filepath.Join(dir, "pi-new")
	writeExecutable(t, newPi, "#!/bin/sh\necho 'pi 1.10.0'\n")

	adapter := piFullAdapter{}
	cmdOld := exec.Command("/bin/true")
	cmdOld.Env = []string{"PI_ACP_PI_BIN=" + oldPi}
	_, err := adapter.prepareLaunch(t.Context(), cmdOld, acpprofile.Profile{ID: "pi", Agent: "pi"}, t.TempDir(), identifier.MustNewSessionID(), "PROMPT", nil)
	if _, ok := errors.AsType[*acpprofile.PiVersionUnsupportedError](err); !ok {
		t.Fatalf("prepareLaunch(pi 0.9.8) = %v, want *PiVersionUnsupportedError", err)
	}

	cmdNew := exec.Command("/bin/true")
	cmdNew.Env = []string{"PI_ACP_PI_BIN=" + newPi}
	if _, err := adapter.prepareLaunch(t.Context(), cmdNew, acpprofile.Profile{ID: "pi", Agent: "pi"}, t.TempDir(), identifier.MustNewSessionID(), "PROMPT", nil); err != nil {
		t.Fatalf("prepareLaunch(pi 1.10.0) = %v, want nil", err)
	}
}

func TestACPToolStateCacheAndUpdatesMerge(t *testing.T) {
	t.Parallel()
	cache := newACPToolStateCache()
	// Exact callID match (Claude claudecode/toolUseId).
	cache.Record("toolu_exact_1", "toolu_exact_1", "shell", json.RawMessage(`{"type":"shell","status":"completed","exit_code":0}`))
	// Verify a different failed/missing ID NEVER steals an exact-ID entry via FIFO.
	if stolen, _ := cache.Take("toolu_failed_other", "shell"); len(stolen) != 0 {
		t.Fatalf("Take(toolu_failed_other) stole exact-ID entry: %s", string(stolen))
	}
	// FIFO match (Antigravity / Pi without claudecode/toolUseId).
	cache.Record("", "ext_synth_2", "shell", json.RawMessage(`{"type":"shell","status":"completed","exit_code":42}`))

	var emitted []events.SessionEvent
	var recorded []schema.Turn
	updates := newACPUpdates("turn-state-1", func(ev events.SessionEvent) {
		emitted = append(emitted, ev)
	}, func(_ string, turn schema.Turn) error {
		recorded = append(recorded, turn)
		return nil
	})
	updates.setToolUnwrapper(claudeFullAdapter{}.unwrapToolCall)
	updates.setToolStateLookup(func(callID, toolName string) json.RawMessage {
		state, _ := cache.Take(callID, toolName)
		return state
	})

	sendCall := func(id, name string) {
		t.Helper()
		if err := updates.Apply(acp.SessionUpdate{
			ToolCall: &acp.SessionUpdateToolCall{
				ToolCallId: acp.ToolCallId(id),
				Name:       &name,
				Title:      name,
				RawInput:   json.RawMessage(`{"command":"echo hi"}`),
				Status:     acp.ToolCallStatusInProgress,
			},
		}); err != nil {
			t.Fatal(err)
		}
		if err := updates.Apply(acp.SessionUpdate{
			ToolCallUpdate: &acp.SessionToolCallUpdate{
				ToolCallId: acp.ToolCallId(id),
				Status:     acp.PatchSet(acp.ToolCallStatusCompleted),
				RawOutput:  acp.PatchSet(json.RawMessage(`"hi"`)),
			},
		}); err != nil {
			t.Fatal(err)
		}
	}

	// First call matches exact claudecode/toolUseId -> exit_code 0.
	sendCall("toolu_exact_1", "mcp__evener__shell")
	// Second call has a different ACP ID -> falls back to FIFO queue -> exit_code 42.
	sendCall("acp_generated_2", "mcp__evener__shell")
	if err := updates.Flush(); err != nil {
		t.Fatal(err)
	}

	var endCodes []int64
	for _, ev := range emitted {
		if data, ok := ev.Data.(events.ToolCallEndData); ok {
			code := apptranscript.ExitCodeFromToolState(data.ToolState)
			if code == nil {
				t.Fatalf("ToolCallEndData missing exit_code in ToolState: %s", string(data.ToolState))
			}
			var obj map[string]any
			if err := json.Unmarshal(data.ToolState, &obj); err != nil {
				t.Fatalf("unmarshal ToolState: %v", err)
			}
			if _, hasACP := obj["acp"]; !hasACP {
				t.Fatalf("ToolState lost acp metadata: %s", string(data.ToolState))
			}
			endCodes = append(endCodes, *code)
		}
	}
	if len(endCodes) != 2 || endCodes[0] != 0 || endCodes[1] != 42 {
		t.Fatalf("live ToolCallEndData exit codes = %v, want [0 42]", endCodes)
	}

	var persistedCodes []int64
	for _, turn := range recorded {
		if turn.Kind == schema.TurnToolResults && len(turn.Message.Content) > 0 && turn.Message.Content[0].ToolResult != nil {
			code := apptranscript.ExitCodeFromToolState(turn.Message.Content[0].ToolResult.ToolState)
			if code == nil {
				t.Fatalf("persisted TurnToolResults missing exit_code: %s", string(turn.Message.Content[0].ToolResult.ToolState))
			}
			persistedCodes = append(persistedCodes, *code)
		}
	}
	if len(persistedCodes) != 2 || persistedCodes[0] != 0 || persistedCodes[1] != 42 {
		t.Fatalf("persisted TurnToolResults exit codes = %v, want [0 42]", persistedCodes)
	}
}

func TestServeACPFullParityAskUserPluginsAndToolState(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	stateDir := t.TempDir()
	sessionID := identifier.MustNewSessionID()

	// Build a minimal plugin with a SessionStart(startup) hook.
	pluginDir := filepath.Join(t.TempDir(), "test-plugin")
	if err := os.MkdirAll(filepath.Join(pluginDir, ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, ".claude-plugin", "plugin.json"), []byte(`{"name":"parity-plugin","version":"1.0.0"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(pluginDir, "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	hooksJSON := `{"hooks":{"SessionStart":[{"matcher":"startup","hooks":[{"type":"command","command":"printf '{\"hookSpecificOutput\":{\"hookEventName\":\"SessionStart\",\"additionalContext\":\"PARITY_STARTUP_CTX_404\"}}'"}]}]}}`
	if err := os.WriteFile(filepath.Join(pluginDir, "hooks", "hooks.json"), []byte(hooksJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	tasks := taskpkg.NewTaskStore(stateDir, sessionID)
	store, err := acpbridge.Open(stateDir, sessionID, "claude", workDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	const testToken = "parity-test-token"
	srv := server.NewServer(server.ServerConfig{
		ACPHarness:      "claude",
		MCPToolsEnabled: true,
		HubToken:        testToken,
		StateDir:        stateDir,
	})
	defer srv.Close()
	ref := appwire.Ref{SourceID: "local", ThreadID: sessionID}.String()
	prepared, err := server.PrepareAppIdentityForRef("local", sessionID, ref, store.TranscriptPath())
	if err != nil {
		t.Fatal(err)
	}
	srv.ReplaceAppIdentity(prepared.WithBootGeneration(store.BootGeneration()), nil)

	w := &acpWorker{
		ctx:        t.Context(),
		id:         sessionID,
		stateDir:   stateDir,
		profile:    "claude",
		store:      store,
		toolStates: newACPToolStateCache(),
	}
	w.srv.Store(srv)
	w.openInputStore()

	var steered int
	fullHost, err := openACPFullHost(acpFullHostOptions{
		ctx:       t.Context(),
		profile:   acpprofile.Profile{ID: "claude", Agent: "claude"},
		cwd:       workDir,
		stateDir:  stateDir,
		sessionID: sessionID,
		tasks:     tasks,
		updateMeta: func(fn func(*schema.SessionMeta)) error {
			return store.UpdateMeta(fn)
		},
		launch: acpFullLaunchConfig{
			pluginDirs: []string{pluginDir},
		},
		emit: w.emit,
	})
	if err != nil {
		t.Fatalf("openACPFullHost: %v", err)
	}
	defer fullHost.Close()
	fullHost.session.SetBootGeneration(store.BootGeneration())
	w.fullHost = fullHost

	// Verify deferred root attachEvents delivers buffered construction-time
	// diagnostics (EventPluginLoaded) once the server is installed.
	var bridgedMu sync.Mutex
	var sawPluginLoaded bool
	fullHost.attachEvents(func(ev events.SessionEvent) {
		if ev.Kind == events.EventPluginLoaded {
			bridgedMu.Lock()
			sawPluginLoaded = true
			bridgedMu.Unlock()
		}
		w.emit(ev)
	})
	testwait.Until(t, "deferred EventPluginLoaded delivered after attachEvents", func() bool {
		bridgedMu.Lock()
		defer bridgedMu.Unlock()
		return sawPluginLoaded
	})
	// Closing a fresh unattached root host must never deadlock either.
	unattached, err := openACPFullHost(acpFullHostOptions{
		ctx:       t.Context(),
		profile:   acpprofile.Profile{ID: "claude", Agent: "claude"},
		cwd:       workDir,
		stateDir:  stateDir,
		sessionID: identifier.MustNewSessionID(),
		tasks:     taskpkg.NewTaskStore(stateDir, identifier.MustNewSessionID()),
	})
	if err != nil {
		t.Fatalf("openACPFullHost(unattached): %v", err)
	}
	unattached.Close()

	srv.SetPendingAskSnapshotFunc(fullHost.session.PendingAskSnapshot)
	srv.RefreshThreadEnvelope()

	// Start notifications and verify SessionStart hook did NOT enqueue steering.
	fullHost.startNotifications(func(text, kind string) error {
		steered++
		return nil
	}, nil, sessionID)
	var drainedNotes int
	fullHost.session.DrainExternalNotifications(func(_ agent.ExternalNotification) error {
		drainedNotes++
		return nil
	})
	if steered != 0 || drainedNotes != 0 {
		t.Fatalf("SessionStart hook triggered autonomous steering before first user turn (steered=%d drained=%d)", steered, drainedNotes)
	}
	contexts, stopReason := fullHost.session.TakeExternalStartupContext()
	if stopReason != "" || len(contexts) != 1 || !strings.Contains(contexts[0], "PARITY_STARTUP_CTX_404") {
		t.Fatalf("startup context = %q stop=%q, want PARITY_STARTUP_CTX_404", contexts, stopReason)
	}

	// Execute ask_user and shell through answerFullTool on an acpMCPService.
	svc := &acpMCPService{
		policy:     acpMCPPolicy{fullEver: true},
		promptLive: func() bool { return true },
		activeTurn: func() string { return "turn-live-1" },
		stateDir:   stateDir,
		sessionID:  sessionID,
		tasks:      tasks,
		emit:       w.emit,
	}
	svc.bindFullHost(fullHost.session)
	svc.bindToolStates(w.toolStates)
	svc.markCommitted()

	callTool := func(toolName, callID string, args any) {
		t.Helper()
		rawArgs, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/call", bytes.NewReader(nil))
		svc.answerFullTool(req.Context(), rec, fullHost.session, reviewmcp.CallRequest{
			Tool:      toolName,
			Arguments: rawArgs,
			Meta:      map[string]any{"claudecode/toolUseId": callID},
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("%s HTTP status = %d, want 200", toolName, rec.Code)
		}
	}

	callTool("shell", "toolu_shell_1", map[string]any{"command": "printf ok"})
	shellState, _ := w.toolStates.Take("toolu_shell_1", "shell")
	if code := apptranscript.ExitCodeFromToolState(shellState); code == nil || *code != 0 {
		t.Fatalf("cached shell ToolState = %s, want exit_code=0", string(shellState))
	}

	// Simulate Antigravity/Pi where claudecode/toolUseId is absent: InvokeExternalTool
	// mints a synthetic ext_* CallID, then ACP ToolCallUpdate rebinds it to acp_ask_99.
	callTool("ask_user", "", map[string]any{
		"questions": []map[string]any{{
			"header":   "Mode",
			"question": "Continue with deployment?",
			"options": []map[string]any{
				{"label": "Yes", "description": "Proceed"},
				{"label": "No", "description": "Hold"},
			},
		}},
	})
	askStateRaw, synthCallID := w.toolStates.Take("acp_ask_99", "ask_user")
	if len(askStateRaw) == 0 || synthCallID == "" {
		t.Fatalf("expected ask_user ToolState and synthetic CallID to be cached, got state=%d id=%q", len(askStateRaw), synthCallID)
	}
	fullHost.session.RebindExternalPendingAskCallID(synthCallID, "acp_ask_99")

	ts := httptest.NewServer(srv)
	defer ts.Close()
	transport, err := dialServeURL(t.Context(), "ws://"+ts.Listener.Addr().String()+"/rpc", testToken)
	if err != nil {
		t.Fatalf("dialServeURL: %v", err)
	}
	client := appwire.NewClient(transport)
	client.Start(t.Context())
	defer client.Close()
	if _, err := client.Initialize(t.Context(), appwire.InitializeParams{ClientInfo: appwire.ClientInfo{Name: "parity-test", Version: "1"}}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	// Emitting ToolCallEnd refreshes the server's PendingAsk facet with the rebound ACP CallID.
	w.emit(events.New(events.ToolCallEndData{CallID: "acp_ask_99", ToolName: "ask_user", ToolState: askStateRaw}))
	threadSnap, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: ref})
	if err != nil {
		t.Fatalf("ThreadRead after ask_user: %v", err)
	}
	if !threadSnap.Thread.Evener.AskPending || threadSnap.Thread.Evener.PendingQuestion == nil {
		t.Fatalf("expected AskPending=true and PendingQuestion on thread/read, got %+v", threadSnap.Thread.Evener)
	}
	if threadSnap.Thread.Evener.PendingAsk == nil || len(threadSnap.Thread.Evener.PendingAsk.Calls) != 1 || threadSnap.Thread.Evener.PendingAsk.Calls[0].TurnID != "turn-live-1" || threadSnap.Thread.Evener.PendingAsk.Calls[0].CallID != "acp_ask_99" {
		t.Fatalf("unexpected PendingAsk: %+v", threadSnap.Thread.Evener.PendingAsk)
	}

	// Clearing on next human turn and refreshing before SetProcessingTurn clears AskPending on thread/read.
	fullHost.session.ClearExternalPendingAsk()
	srv.RefreshPendingAsk()
	w.emit(events.New(events.ExecutionStartedData{TurnID: "turn-live-2"}))
	threadAfter, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: ref})
	if err != nil {
		t.Fatalf("ThreadRead after clear: %v", err)
	}
	if threadAfter.Thread.Evener.AskPending || threadAfter.Thread.Evener.PendingQuestion != nil {
		t.Fatalf("expected AskPending=false after clear, got %+v", threadAfter.Thread.Evener)
	}
	if threadAfter.Thread.Evener.Manager {
		t.Fatalf("expected non-manager ACP root to report Manager=false")
	}
	if threadAfter.Thread.Evener.SessionSpawning {
		t.Fatalf("expected ACP root to report SessionSpawning=false")
	}

	// Publishing Manager on a full-mode ACP server exposes Evener.Manager=true
	// over both thread/read and thread/list so the hub admits Manager tool calls.
	srv.SetManager(true, true)
	mgrRead, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: ref})
	if err != nil {
		t.Fatalf("ThreadRead(manager): %v", err)
	}
	if !mgrRead.Thread.Evener.Manager || !mgrRead.Thread.Evener.ProjectManager {
		t.Fatalf("expected ThreadRead Evener.Manager=true for full-mode Manager")
	}
	mgrList, err := client.ThreadList(t.Context(), appwire.ThreadListParams{})
	if err != nil {
		t.Fatalf("ThreadList(manager): %v", err)
	}
	if len(mgrList.Data) == 0 || !mgrList.Data[0].Evener.Manager || !mgrList.Data[0].Evener.ProjectManager {
		t.Fatalf("expected ThreadList Evener.Manager=true for full-mode Manager, got %+v", mgrList.Data)
	}
}

type stubManagerHubClient struct {
	lastReq appwire.SessionOperationRequest
}

func (c *stubManagerHubClient) State(context.Context) (appwire.ManagerView, error) {
	return appwire.ManagerView{}, nil
}

func (c *stubManagerHubClient) Invoke(_ context.Context, req appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	c.lastReq = req
	if req.Message != nil {
		return appwire.SessionOperationResponse{Message: &appwire.SessionMessageResponse{Delivery: appwire.SessionMessageWoken, MessageID: req.Message.ClientMutationID}}, nil
	}
	return appwire.SessionOperationResponse{
		Queue: &appwire.TurnQueueResponse{
			Receipt: appwire.MutationReceipt{ClientMutationID: "m1"},
		},
	}, nil
}

func (c *stubManagerHubClient) Watch(context.Context, appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	ch := make(chan appwire.SessionWatchUpdate)
	close(ch)
	return ch, nil
}

// A harness session reaches the hub's sessions through delegate_send, as a
// Manager or as a peer, whether or not it may also delegate to ACP children.
func TestServeACPFullHubDelegateSendRouting(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		launch    acpFullLaunchConfig
		arguments string
		reached   func(appwire.SessionOperationRequest) bool
	}{
		"manager": {
			launch:    acpFullLaunchConfig{manager: true},
			arguments: `{"to":"local:target-session","input_mode":"queue","client_mutation_id":"cm-mgr-1","expected_instance_id":"inst-1","content":"HUB_MSG_88"}`,
			reached: func(r appwire.SessionOperationRequest) bool {
				return r.Queue != nil && r.Queue.Ref == "local:target-session" && len(r.Queue.Input) == 1 && r.Queue.Input[0].Text == "HUB_MSG_88"
			},
		},
		"peer": {
			launch:    acpFullLaunchConfig{peerMessaging: true},
			arguments: `{"to":"local:target-session","content":"HUB_MSG_88"}`,
			reached: func(r appwire.SessionOperationRequest) bool {
				return r.Message != nil && r.Message.Ref == "local:target-session" && r.Message.Text == "HUB_MSG_88"
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testACPHubDelegateSendRouting(t, tc.launch, tc.arguments, tc.reached)
		})
	}
}

func testACPHubDelegateSendRouting(t *testing.T, launch acpFullLaunchConfig, arguments string, reached func(appwire.SessionOperationRequest) bool) {
	t.Helper()
	workDir := t.TempDir()
	stateDir := t.TempDir()
	sessionID := identifier.MustNewSessionID()
	tasks := taskpkg.NewTaskStore(stateDir, sessionID)

	fullHost, err := openACPFullHost(acpFullHostOptions{
		ctx:       t.Context(),
		profile:   acpprofile.Profile{ID: "claude", Agent: "claude"},
		cwd:       workDir,
		stateDir:  stateDir,
		sessionID: sessionID,
		tasks:     tasks,
		launch:    launch,
	})
	if err != nil {
		t.Fatalf("openACPFullHost: %v", err)
	}
	defer fullHost.Close()

	hubClient := &stubManagerHubClient{}
	fullHost.session.SetHubClient(hubClient)

	for _, delegationEver := range []bool{false, true} {
		hubClient.lastReq = appwire.SessionOperationRequest{}
		svc := &acpMCPService{
			grant:      "mgr-grant",
			policy:     acpMCPPolicy{fullEver: true, delegationEver: delegationEver},
			promptLive: func() bool { return true },
			activeTurn: func() string { return "turn-mgr-parent" },
			stateDir:   stateDir,
			sessionID:  sessionID,
			tasks:      tasks,
		}
		svc.bindFullHost(fullHost.session)
		svc.markCommitted()

		// Verify /tools advertises delegate_send exactly once even when delegationEver is true.
		toolsRec := httptest.NewRecorder()
		toolsReq := httptest.NewRequest(http.MethodGet, "/tools", nil)
		toolsReq.Header.Set(reviewmcp.GrantHeader, "mgr-grant")
		svc.answerTools(toolsRec, toolsReq)
		var listed []reviewmcp.Tool
		if err := json.Unmarshal(toolsRec.Body.Bytes(), &listed); err != nil {
			t.Fatalf("unmarshal /tools: %v", err)
		}
		count := 0
		for _, td := range listed {
			if td.Name == "delegate_send" {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("delegationEver=%v: delegate_send advertised %d times, want 1", delegationEver, count)
		}

		// Call delegate_send through answerCall.
		body, err := json.Marshal(reviewmcp.CallRequest{
			Tool:      "delegate_send",
			Arguments: json.RawMessage(arguments),
		})
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/call", bytes.NewReader(body))
		req.Header.Set(reviewmcp.GrantHeader, "mgr-grant")
		svc.answerCall(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("delegationEver=%v: HTTP status = %d, want 200", delegationEver, rec.Code)
		}
		if !reached(hubClient.lastReq) {
			t.Fatalf("delegationEver=%v: hub client did not receive delegate_send: %+v (body=%s)", delegationEver, hubClient.lastReq, rec.Body.String())
		}
	}
}
