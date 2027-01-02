package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/e2ecap"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
	daemonserver "primeradiant.com/evener/server"
	"primeradiant.com/evener/test/e2e/fakellm"
)

// The only scripted component is the provider. B observes and approves the
// restricted A worker through B's actual reverse-attached host registry.
func requireLocalhostSSHHubE2E(t *testing.T) {
	t.Helper()
	if os.Getenv("EVENER_SSH_E2E") != "1" || os.Getenv("EVENER_SSH_E2E_DEPLOY") != "1" {
		t.Skip("requires both SSH E2E opt-ins; uses only disposable localhost SSH fixtures")
	}
	e2ecap.RequireLoopbackBind(t)
	e2ecap.RequireProcessInspect(t)
	if testing.Short() {
		t.Skip("live-stack e2e: localhost SSH, two hubs and daemons")
	}
	probe, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	if err := exec.CommandContext(probe, "ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=3", "localhost", "true").Run(); err != nil {
		t.Fatalf("required localhost SSH unavailable: %v", err)
	}
}

func TestE2E_ManagerReadinessRemoteApprovalSSH(t *testing.T) {
	requireLocalhostSSHHubE2E(t)
	provider, err := fakellm.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(provider.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	a, aHuman, b, bHuman, _, bHubID := startManagerReadinessAttachedFixture(ctx, t, provider)

	// The denied target is owned by this test, outside A's worker workspace.
	outside := filepath.Join(t.TempDir(), "remote-approval-target.txt")
	before := []byte("before remote approval\n")
	approved := []byte("approved by B Manager\n")
	if err := os.WriteFile(outside, before, 0o600); err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel(a.workDir, outside)
	if err != nil || rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		t.Fatalf("approval target %q must be outside worker workspace %q: relative=%q err=%v", outside, a.workDir, rel, err)
	}
	worker, err := clientRequest[appwire.ThreadStartResponse](ctx, aHuman, appwire.MethodThreadStart, appwire.ThreadStartParams{
		Harness: "evener", CWD: a.workDir, Model: a.model,
		LaunchOverrides: &appwire.LaunchConfigLayer{Sandbox: "restricted"},
	})
	if err != nil {
		t.Fatal(err)
	}
	workerRef := worker.Thread.Evener.Ref
	t.Cleanup(func() {
		shutdown, stop := context.WithTimeout(context.Background(), 20*time.Second)
		defer stop()
		if _, err := clientRequest[appwire.EmptyResponse](shutdown, aHuman, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: workerRef}); err != nil {
			t.Errorf("A worker shutdown: %v", err)
		}
	})
	workerParsed, err := appwire.ParseRef(workerRef)
	if err != nil {
		t.Fatal(err)
	}
	remoteRef := (appwire.Ref{SourceID: "readiness-a", ThreadID: workerParsed.ThreadID}).String()
	owner, err := clientRequest[appwire.ThreadReadResponse](ctx, aHuman, appwire.MethodThreadRead, appwire.ThreadReadParams{Ref: workerRef})
	if err != nil {
		t.Fatal(err)
	}
	if owner.Thread.Evener.Ref != workerRef || owner.Thread.Evener.InstanceID == "" || owner.Thread.Evener.InstanceID != worker.Thread.Evener.InstanceID || owner.Thread.Evener.Manager || owner.Thread.Evener.ParentRef != "" || owner.Thread.Evener.Access == nil || owner.Thread.Evener.Access.Sandbox != "restricted" {
		t.Fatalf("A-owned independent restricted worker: %+v", owner.Thread.Evener)
	}

	const opening = "READINESS-B-REMOTE-APPROVAL"
	const task = "READINESS-A-RESTRICTED-WRITE"
	const finished = "READINESS-A-WRITE-FINISHED"
	manager, err := clientRequest[appwire.ThreadStartResponse](ctx, bHuman, appwire.MethodThreadStart, appwire.ThreadStartParams{
		Harness: "evener", CWD: b.workDir, Model: b.model, Manager: true,
		LaunchOverrides: &appwire.LaunchConfigLayer{Sandbox: "off"},
		Input:           []appwire.InputItem{{Type: "text", Text: opening}},
	})
	if err != nil {
		t.Fatal(err)
	}
	managerRef := manager.Thread.Evener.Ref
	t.Cleanup(func() {
		shutdown, stop := context.WithTimeout(context.Background(), 20*time.Second)
		defer stop()
		if _, err := clientRequest[appwire.EmptyResponse](shutdown, bHuman, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: managerRef}); err != nil {
			t.Errorf("B Manager shutdown: %v", err)
		}
	})
	managerID, err := appwire.ParseRef(managerRef)
	if err != nil {
		t.Fatal(err)
	}
	wantActor := (appwire.Ref{SourceID: bHubID, ThreadID: managerID.ThreadID}).String()
	call, err := provider.Next(ctx.Done())
	if err != nil || !call.Contains(opening) || !managerRequestHasTool(call, "job_watch") {
		t.Fatalf("B Manager opening: call=%v err=%v", call, err)
	}
	call.RespondToolCall("job_watch", map[string]any{"operation": "create", "hub": map[string]any{"ref": remoteRef, "events": []string{"approval"}}})
	call, err = provider.Next(ctx.Done())
	if err != nil || !call.Contains(opening) {
		t.Fatalf("B watch registration: call=%v err=%v", call, err)
	}
	watches, err := clientRequest[appwire.SessionWatchesResponse](ctx, bHuman, appwire.MethodEvenerThreadWatchesList, appwire.SessionActivityListParams{Ref: managerRef})
	if err != nil {
		t.Fatal(err)
	}
	watchID := ""
	for _, row := range watches.Watches {
		if row.Watch.Target == remoteRef && row.Watch.Active && row.State == appwire.SessionWatchStateArmed && row.SourceRef == managerRef && row.ReceiverRef == managerRef {
			watchID = row.Watch.ID
		}
	}
	if watchID == "" {
		t.Fatalf("B shared watch not armed for remote A worker: %+v", watches.Watches)
	}
	call.RespondToolCall("communicate", communicateArgs("remote approval watch armed"))
	awaitThread(ctx, t, bHuman, managerRef, "B Manager waiting with approval watch", func(thread appwire.Thread) bool { return thread.Status.Type == appwire.ThreadStatusIdle })

	// A's ordinary human RPC starts the worker but never subscribes to its
	// thread or resolves the approval. B's watch is already armed.
	if _, err := clientRequest[appwire.TurnStartResponse](ctx, aHuman, appwire.MethodTurnStart, appwire.TurnStartParams{
		Ref: workerRef, ExpectedInstanceID: owner.Thread.Evener.InstanceID, ClientMutationID: newMutationID(t),
		Input: []appwire.InputItem{{Type: "text", Text: task}},
	}); err != nil {
		t.Fatal(err)
	}
	workerFirst, err := provider.Next(ctx.Done())
	if err != nil || !workerFirst.Contains(task) || !managerRequestHasTool(workerFirst, "write_file") {
		t.Fatalf("real A worker provider request: call=%v err=%v", workerFirst, err)
	}
	workerFirst.RespondToolCall("write_file", map[string]any{"file_path": outside, "content": string(approved)})
	// Only the remote approval event can wake the idle Manager. The event's
	// watch ID is independently obtained from B's durable watch activity.
	call, err = provider.Next(ctx.Done())
	if err != nil || !call.Contains(opening) || !call.Contains(watchID) {
		t.Fatalf("B Manager missed A approval watch %q: call=%v err=%v", watchID, call, err)
	}
	call.RespondToolCall("job_status", map[string]any{"hub": map[string]any{"ref": remoteRef}})
	call, err = provider.Next(ctx.Done())
	if err != nil || !call.Contains(opening) {
		t.Fatalf("B read pending A escalation: call=%v err=%v", call, err)
	}
	var pending appwire.SessionOperationResponse
	if !managerToolResult(call, &pending) || pending.Read == nil || pending.Read.Thread.Evener.Ref != remoteRef || pending.Read.Thread.Evener.InstanceID != owner.Thread.Evener.InstanceID || len(pending.Read.Thread.Evener.PendingEscalations) != 1 {
		t.Fatalf("B Manager pending remote escalation: %+v refusal=%s", pending, managerToolRefusal(call))
	}
	escalation := pending.Read.Thread.Evener.PendingEscalations[0]
	if escalation.EscalationID == "" || escalation.Tool != "write_file" || escalation.DeniedPath != outside {
		t.Fatalf("pending escalation not the real denied A write: %+v", escalation)
	}
	actual, err := os.ReadFile(outside)
	if err != nil || !bytes.Equal(actual, before) {
		t.Fatalf("A target changed while approval pending: bytes=%q err=%v", actual, err)
	}
	beforeTurns, err := readTranscriptTurns(ctx, aHuman, workerRef, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, turn := range beforeTurns {
		for _, item := range turn.Items {
			if item.EventKind == appwire.ThreadItemEventKindApprovalDecision {
				t.Fatalf("A saved a decision before B approved: %+v", item)
			}
		}
	}
	call.RespondToolCall("session_control", map[string]any{"action": "approval", "arguments": map[string]any{"ref": remoteRef, "escalationId": escalation.EscalationID, "approve": true}})
	var workerAfter *fakellm.Call
	confirmed := false
	for workerAfter == nil || !confirmed {
		call, err = provider.Next(ctx.Done())
		if err != nil {
			t.Fatalf("await approved A worker/B Manager: %v", err)
		}
		switch {
		case call.Contains(opening):
			var controlled appwire.SessionOperationResponse
			if !managerToolResult(call, &controlled) || controlled.Control == nil || controlled.Control.Actor.Kind != "manager" || controlled.Control.Actor.ManagerRef != managerRef {
				t.Fatalf("B Manager approval control: %+v refusal=%s", controlled, managerToolRefusal(call))
			}
			confirmed = true
			call.RespondToolCall("communicate", communicateArgs("A approval granted"))
		case call.Contains(task):
			workerAfter = call
		default:
			t.Fatalf("unexpected provider call after B approval: %v", call.Texts())
		}
	}
	actual, err = os.ReadFile(outside)
	if err != nil || !bytes.Equal(actual, approved) {
		t.Fatalf("approved A write not on disk: bytes=%q err=%v", actual, err)
	}
	workerAfter.RespondToolCall("communicate", communicateArgs(finished))
	awaitThread(ctx, t, aHuman, workerRef, "A worker terminal", func(thread appwire.Thread) bool { return thread.Status.Type == appwire.ThreadStatusIdle })
	workerTurns, err := readTranscriptTurns(ctx, aHuman, workerRef, "")
	if err != nil {
		t.Fatal(err)
	}
	approvalDecisions, successfulWrites := 0, 0
	for _, turn := range workerTurns {
		calls := map[string]appwire.ThreadItem{}
		for _, item := range turn.Items {
			if item.ToolName == "write_file" && item.CallID != "" && item.ArgumentsJSON != "" {
				calls[item.CallID] = item
			}
			if item.EventKind == appwire.ThreadItemEventKindApprovalDecision {
				approvalDecisions++
				var raw map[string]map[string]json.RawMessage
				if err := json.Unmarshal(item.Raw, &raw); err != nil {
					t.Fatal(err)
				}
				decision := raw["approvalDecision"]
				var escalationID, tool, deniedPath string
				var approvedDecision bool
				decodeErr := json.Unmarshal(decision["escalationId"], &escalationID)
				if decodeErr == nil {
					decodeErr = json.Unmarshal(decision["approved"], &approvedDecision)
				}
				if decodeErr == nil {
					decodeErr = json.Unmarshal(decision["tool"], &tool)
				}
				if decodeErr == nil {
					decodeErr = json.Unmarshal(decision["deniedPath"], &deniedPath)
				}
				if decodeErr != nil || escalationID != escalation.EscalationID || !approvedDecision || tool != "write_file" || deniedPath != outside || item.Actor == nil || item.Actor.Kind != "manager" || item.Actor.ManagerRef != wantActor {
					t.Fatalf("A saved approval decision differs from B actor/escalation: item=%+v decoded=%+v err=%v wantActor=%s", item, decision, decodeErr, wantActor)
				}
			}
		}
		for _, item := range turn.Items {
			call, exists := calls[item.CallID]
			if !exists || item.ToolName != "write_file" || item.Status != appwire.TurnStatusCompleted || item.Error != "" {
				continue
			}
			var args struct {
				FilePath string `json:"file_path"`
				Content  string `json:"content"`
			}
			if err := json.Unmarshal([]byte(call.ArgumentsJSON), &args); err != nil || args.FilePath != outside || args.Content != string(approved) {
				t.Fatalf("saved A write call is not denied target/content: %+v args=%+v err=%v", call, args, err)
			}
			successfulWrites++
		}
	}
	if approvalDecisions != 1 || successfulWrites != 1 || !workerTerminalAccepted(workerTurns, finished) {
		t.Fatalf("A saved result: decisions=%d writes=%d terminal=%t items=%v", approvalDecisions, successfulWrites, workerTerminalAccepted(workerTurns, finished), managerItemSummary(workerTurns))
	}
	managerTurns, err := readTranscriptTurns(ctx, bHuman, managerRef, "")
	if err != nil {
		t.Fatal(err)
	}
	assertSavedRemoteApprovalManager(t, managerTurns, managerRef, remoteRef, outside, watchID, escalation.EscalationID)
	watches, err = clientRequest[appwire.SessionWatchesResponse](ctx, bHuman, appwire.MethodEvenerThreadWatchesList, appwire.SessionActivityListParams{Ref: managerRef})
	if err != nil {
		t.Fatal(err)
	}
	foundWatch := false
	for _, row := range watches.Watches {
		if row.Watch.ID == watchID && row.Watch.Target == remoteRef && row.Watch.Deliveries > 0 && row.SourceRef == managerRef && row.ReceiverRef == managerRef {
			foundWatch = true
		}
	}
	if !foundWatch {
		t.Fatalf("B watch delivery missing from saved activity: %+v", watches.Watches)
	}
	// Ordinary non-subscribing human reads must still work after the Manager's
	// independent watch and control completed.
	last, err := clientRequest[appwire.ThreadReadResponse](ctx, aHuman, appwire.MethodThreadRead, appwire.ThreadReadParams{Ref: workerRef})
	if err != nil || last.Thread.Evener.InstanceID != owner.Thread.Evener.InstanceID {
		t.Fatalf("ordinary A human read after approval: %+v %v", last, err)
	}
	t.Logf("remote approval evidence: watch=%s escalation=%s savedDecisionActor=%s decisions=%d successfulWrites=%d terminalAccepted=true", watchID, escalation.EscalationID, wantActor, approvalDecisions, successfulWrites)
}

func assertSavedRemoteApprovalManager(t *testing.T, turns []appwire.Turn, managerRef, remoteRef, outside, watchID, escalationID string) {
	t.Helper()
	if managerWatchNotices(turns, watchID) < 1 {
		t.Fatalf("B saved transcript has no correlated watch wake: %v", managerItemSummary(turns))
	}
	watchCalls, reads, controls := 0, 0, 0
	for _, turn := range turns {
		calls := map[string]appwire.ThreadItem{}
		for _, item := range turn.Items {
			if item.CallID != "" && item.ArgumentsJSON != "" {
				calls[item.CallID] = item
			}
		}
		for _, item := range turn.Items {
			call, ok := calls[item.CallID]
			if !ok || item.ToolName != call.ToolName || item.Output == "" {
				continue
			}
			switch call.ToolName {
			case "job_watch":
				var args struct {
					Operation string `json:"operation"`
					Hub       struct {
						Ref    string   `json:"ref"`
						Events []string `json:"events"`
					} `json:"hub"`
				}
				if err := json.Unmarshal([]byte(call.ArgumentsJSON), &args); err != nil || args.Operation != "create" || args.Hub.Ref != remoteRef || len(args.Hub.Events) != 1 || args.Hub.Events[0] != "approval" {
					t.Fatalf("B saved watch did not target A approval: %+v err=%v", call, err)
				}
				watchCalls++
			case "job_status":
				var response appwire.SessionOperationResponse
				if err := json.Unmarshal([]byte(item.Output), &response); err != nil || response.Actor.Kind != "manager" || response.Actor.ManagerRef != managerRef || response.Read == nil || response.Read.Thread.Evener.Ref != remoteRef || len(response.Read.Thread.Evener.PendingEscalations) != 1 || response.Read.Thread.Evener.PendingEscalations[0].EscalationID != escalationID || response.Read.Thread.Evener.PendingEscalations[0].DeniedPath != outside {
					t.Fatalf("B saved read not A pending escalation: %+v err=%v", item, err)
				}
				reads++
			case "session_control":
				var args struct {
					Action    string                                 `json:"action"`
					Arguments appwire.SandboxEscalationResolveParams `json:"arguments"`
				}
				var response appwire.SessionOperationResponse
				if err := json.Unmarshal([]byte(call.ArgumentsJSON), &args); err != nil || args.Action != "approval" || args.Arguments.Ref != remoteRef || args.Arguments.EscalationID != escalationID || !args.Arguments.Approve {
					t.Fatalf("B saved control not A approval: %+v args=%+v err=%v", call, args, err)
				}
				if err := json.Unmarshal([]byte(item.Output), &response); err != nil || response.Control == nil || response.Control.Actor.Kind != "manager" || response.Control.Actor.ManagerRef != managerRef {
					t.Fatalf("B saved control result not Manager: %+v err=%v", item, err)
				}
				controls++
			}
		}
	}
	if watchCalls != 1 || reads != 1 || controls != 1 {
		t.Fatalf("B saved call/result counts: watch=%d read=%d control=%d items=%v", watchCalls, reads, controls, managerItemSummary(turns))
	}
}

// TestHumanQueueControlsRejectForgedManagerProof pins that a human client cannot
// attribute its own queue control to a Manager.
//
// Every sibling input RPC (start, queue, steer, approval) rejects a
// caller-supplied managerProof, because that field is how the Manager path tells
// the target who acted. drainAsSteer and promoteQueuedAsSteer were missing the
// guard, while the hub forwards a supplied proof after stamping the target's live
// binding ID and the runtime only checks that the binding is live and that the
// claimed ref differs from the target. A client already entitled to human
// controls could therefore write a durable record naming a Manager that never
// acted: no new power, but a falsified audit trail.
//
// The assertion is that the daemon is never reached. If the proof survived, the
// operation would have run; a wording check would only pin the message.
func TestHumanQueueControlsRejectForgedManagerProof(t *testing.T) {
	var reached []string
	daemon := appserver.NewServer(appserver.ServerConfig{ServerName: "daemon", SourceID: "local"})
	appserver.HandleTyped(daemon.Router(), appwire.MethodTurnDrainAsSteer, func(_ context.Context, _ appwire.TurnDrainAsSteerParams) (appwire.TurnDrainAsSteerResponse, error) {
		reached = append(reached, appwire.MethodTurnDrainAsSteer)
		return appwire.TurnDrainAsSteerResponse{}, nil
	})
	appserver.HandleTyped(daemon.Router(), appwire.MethodTurnPromoteQueuedAsSteer, func(_ context.Context, _ appwire.TurnPromoteQueuedAsSteerParams) (appwire.TurnPromoteQueuedAsSteerResponse, error) {
		reached = append(reached, appwire.MethodTurnPromoteQueuedAsSteer)
		return appwire.TurnPromoteQueuedAsSteerResponse{}, nil
	})
	daemonHTTP := httptest.NewServer(http.HandlerFunc(daemon.ServeWebSocket))
	defer daemonHTTP.Close()

	runDir := t.TempDir()
	writeRendezvous(t, runDir, rendezvous.Entry{
		PID:       os.Getpid(),
		Protocol:  appwire.ProtocolVersion,
		Endpoint:  "ws" + strings.TrimPrefix(daemonHTTP.URL, "http"),
		SourceID:  "local",
		ThreadID:  "th_1",
		SessionID: "sess_1",
	})
	roster := hubcore.NewRoster(runDir, nil)
	roster.Refresh()
	hub := newHubRPCTestServer(t, testWebConfig(t, hubcore.WebConfig{
		RunDir: runDir,
		Roster: roster,
	}))
	defer hub.Close()
	client := dialHubRPC(t, hub)
	defer client.Close()
	mustInitializeHubClient(t, client)

	forged := &appwire.SessionActorProof{CallerRef: "local:someone-else", Actor: appwire.SessionActor{Kind: "manager"}}
	cases := []struct {
		name   string
		method string
		params any
	}{
		{"drain", appwire.MethodTurnDrainAsSteer, appwire.TurnDrainAsSteerParams{Ref: "local:th_1", ClientMutationID: "forged-drain", ExpectedInstanceID: "sess_1", ManagerProof: forged}},
		{"promote", appwire.MethodTurnPromoteQueuedAsSteer, appwire.TurnPromoteQueuedAsSteerParams{Ref: "local:th_1", Index: 0, ClientMutationID: "forged-promote", ExpectedInstanceID: "sess_1", ExpectedEntryID: "entry-1", ManagerProof: forged}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out json.RawMessage
			err := client.Request(context.Background(), tc.method, tc.params, &out)
			if err == nil {
				t.Fatalf("human %s accepted a forged Manager proof", tc.method)
			}
			var wire appwire.WireError
			if !errors.As(err, &wire) || wire.Code != appwire.CodeInvalidParams {
				t.Fatalf("refusal for %s = %v, want an InvalidParams wire error", tc.method, err)
			}
			for _, method := range reached {
				if method == tc.method {
					t.Fatalf("the forged proof reached the daemon for %s", tc.method)
				}
			}
		})
	}
}

type awaitAnswerPagingProvider struct {
	mu      sync.Mutex
	worker  string
	manager string
	wStep   int
	mStep   int
	target  string
}

func (*awaitAnswerPagingProvider) Name() string { return "openai" }
func (*awaitAnswerPagingProvider) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func (p *awaitAnswerPagingProvider) Complete(_ context.Context, req llm.Request) (llm.Response, error) {
	if req.SessionID == "" {
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "title"}}}}, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if req.SessionID == p.worker {
		p.wStep++
		if p.wStep == 1 {
			return activityRelayTool("communicate", map[string]any{
				"content": "Confirm the database choice",
				"next":    schema.CommunicateNextSendAndAwaitAnswer,
			}), nil
		}
		return activityRelayTool("communicate", map[string]any{
			"content": "Configured postgres",
			"next":    schema.CommunicateNextSendAndEndTurn,
		}), nil
	}
	if req.SessionID == p.manager {
		p.mStep++
		if p.mStep == 1 {
			return activityRelayTool("job_watch", map[string]any{
				"operation": "create",
				"hub": map[string]any{
					"ref":        p.target,
					"events":     []string{"communicate"},
					"completion": true,
				},
			}), nil
		}
		return activityRelayTool("communicate", map[string]any{
			"content": "watching",
			"next":    schema.CommunicateNextSendAndEndTurn,
		}), nil
	}
	return llm.Response{}, fmt.Errorf("unexpected session %q", req.SessionID)
}

// TestManagerLateCompletionWatchSettlesAfterQuietWakesPushAwaitAnswerPastWindow
// reproduces #8364 through real sessions, real daemon thread/read, real hub
// observation Watch, and real AnswerContinuation: >40 quiet background wakes
// push the paused send_and_await_answer turn out of the initial 40-item
// snapshot page before the Manager registers a fresh completion watch.
func TestManagerLateCompletionWatchSettlesAfterQuietWakesPushAwaitAnswerPastWindow(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	stateDir := filepath.Join(t.TempDir(), "project-await-paging-0000000000")
	workDir, runDir := t.TempDir(), t.TempDir()
	script := &awaitAnswerPagingProvider{}
	llmClient := llm.NewClient()
	llmClient.Register(script)

	workerCfg := agent.SessionConfig{
		StateDir:      stateDir,
		Sandbox:       "off",
		AgentsDocPath: filepath.Join(workDir, "absent-AGENTS.md"),
	}
	worker, err := agent.NewSession(llmClient, provider.NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(workDir), workerCfg)
	if err != nil {
		t.Fatal(err)
	}
	workerID := worker.ID()
	script.worker = workerID

	// Turn A pauses with send_and_await_answer.
	if _, err := worker.ProcessInput(ctx, "start task", nil); err != nil {
		t.Fatal(err)
	}
	if !worker.AwaitingAnswer() {
		t.Fatal("worker did not enter awaitingAnswer after send_and_await_answer")
	}
	pausedTurnID := worker.LatestExecutionTurnID()
	if pausedTurnID == "" {
		t.Fatal("worker recorded no paused execution turn ID")
	}
	workerMeta := worker.Meta()
	transcriptPath := worker.TranscriptPath()
	worker.Close()

	// Append 45 quiet notification wakes so Turn A falls past the 40-item page.
	writer, err := transcript.OpenWriter(transcriptPath)
	if err != nil {
		t.Fatal(err)
	}
	yes := true
	quietState, err := json.Marshal(schema.CommunicateToolState{
		Accepted:  &yes,
		EndTurn:   &yes,
		Quiet:     &yes,
		QuietNote: "background tick",
	})
	if err != nil {
		t.Fatal(err)
	}
	const quietWakeCount = appwire.TranscriptItemPageLimit + 5
	lastWakeTurnID := ""
	for i := 1; i <= quietWakeCount; i++ {
		turnID := fmt.Sprintf("wake-%02d", i)
		callID := fmt.Sprintf("quiet-%02d", i)
		lastWakeTurnID = turnID
		for _, entry := range []schema.Turn{
			{
				Format:       schema.TurnFormatIdentity,
				TurnID:       turnID,
				TurnKind:     schema.TurnSpanExecution,
				Kind:         schema.TurnSteering,
				SteeringKind: events.SteeringKindNotification,
				Message:      llm.User(fmt.Sprintf("tick %d", i)),
			},
			{
				Format:  schema.TurnFormatIdentity,
				TurnID:  turnID,
				RoundID: "r1",
				Kind:    schema.TurnAssistant,
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentPart{{
						Kind: llm.ContentToolCall,
						ToolCall: &llm.ToolCallData{
							ID:        callID,
							Name:      "communicate",
							Arguments: json.RawMessage(`{"content":"background tick","next":"log_quietly_and_end_turn"}`),
						},
					}},
				},
			},
			{
				Format:  schema.TurnFormatIdentity,
				TurnID:  turnID,
				RoundID: "r1",
				Kind:    schema.TurnToolResults,
				Message: llm.Message{
					Role: llm.RoleTool,
					Content: []llm.ContentPart{{
						Kind: llm.ContentToolResult,
						ToolResult: &llm.ToolResultData{
							ToolCallID: callID,
							Name:       "communicate",
							Content:    `{"accepted":true,"quiet":true}`,
							ToolState:  quietState,
						},
					}},
				},
			},
			{
				Format:     schema.TurnFormatIdentity,
				TurnID:     turnID,
				Kind:       schema.TurnCompletion,
				Completion: &schema.TurnCompletionInfo{Status: schema.TurnCompleted},
			},
		} {
			if _, err := writer.Record(entry, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	// Restore the worker from the real durable transcript.
	worker, err = agent.RestoreSessionFromMetaWithConfig(
		llmClient,
		provider.NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(workDir),
		workerMeta,
		agent.RestoreSessionConfig{
			StateDir:      stateDir,
			AgentsDocPath: filepath.Join(workDir, "absent-AGENTS.md"),
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(worker.Close)
	if !worker.AwaitingAnswer() {
		t.Fatal("restored worker lost awaitingAnswer after 45 quiet wakes")
	}

	workerRef := "local:" + workerID
	workerDaemon := daemonserver.NewServer(daemonserver.ServerConfig{})
	t.Cleanup(workerDaemon.Close)
	t.Cleanup(func() { _ = workerDaemon.AppServer().Shutdown(context.Background()) })
	prepared, err := daemonserver.PrepareAppIdentityForRef("local", workerID, workerRef, worker.TranscriptPath())
	if err != nil {
		t.Fatal(err)
	}
	gen, err := schema.NextBootGeneration(stateDir, workerID, 0)
	if err != nil {
		t.Fatal(err)
	}
	workerDaemon.WireTranscriptHistory(worker)
	workerDaemon.SetSessionTools(func() *agent.Session { return worker })
	workerDaemon.ReplaceAppIdentity(prepared.WithRecordedLength(worker.TranscriptRecordedLength()).WithBootGeneration(appwire.BootGeneration(gen)), nil)
	seedDaemonStatus(workerDaemon, daemonserver.StatusInfo{SessionID: workerID, State: "awaiting", WorkingDir: workDir})
	workerDaemon.SetThreadEnvelopeSource(descendantWatchEnvelope{sessionTaskEnvelopeSource{sess: worker}})
	workerDaemon.RefreshThreadEnvelope()
	worker.ConsumeEventsLossless(func(event events.SessionEvent) {
		daemonserver.BridgeEvent(workerDaemon, event, nil)
	}, func() {})

	workerHTTP := httptest.NewServer(http.HandlerFunc(workerDaemon.AppServer().ServeWebSocket))
	t.Cleanup(workerHTTP.Close)

	manager, err := agent.NewSession(llmClient, provider.NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(workDir), agent.SessionConfig{
		StateDir:      stateDir,
		Manager:       true,
		Sandbox:       "off",
		AgentsDocPath: filepath.Join(workDir, "absent-AGENTS.md"),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(manager.Close)
	managerID := manager.ID()
	script.manager = managerID
	script.target = workerRef

	workerEntry := rendezvous.Entry{
		PID: os.Getpid(), Protocol: appwire.ProtocolVersion, Endpoint: workerHTTP.URL,
		SourceID: "local", ThreadID: workerID, SessionID: workerID, InstanceID: workerID,
		WorkspaceRef: workerRef, WorkingDir: workDir, StateDir: stateDir,
	}
	managerEntry := rendezvous.Entry{
		PID: os.Getpid(), Protocol: appwire.ProtocolVersion, Endpoint: workerHTTP.URL,
		SourceID: "local", ThreadID: managerID, SessionID: managerID, InstanceID: managerID,
		WorkspaceRef: "local:" + managerID, WorkingDir: workDir, StateDir: stateDir,
	}
	if _, err := rendezvous.Write(runDir, workerEntry); err != nil {
		t.Fatal(err)
	}
	roster := hubcore.NewRoster(runDir, &hubcore.StatusProber{})
	if err := roster.RefreshAndWait(ctx); err != nil {
		t.Fatal(err)
	}
	source := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
		return []appsource.LocalDaemonEntry{
			{Entry: workerEntry, SessionID: workerID},
			{Entry: managerEntry, SessionID: managerID, Manager: true},
		}
	}, workerHTTP.Client())
	configureObservationTargetSessionTools(workerDaemon, source)
	sources := appsource.NewRegistry()
	sources.Add(source)
	cfg := testWebConfig(t, hubcore.WebConfig{
		StateDir:    stateDir,
		RunDir:      runDir,
		Past:        closeOnCleanup(t, hubcore.NewPastIndex(stateDir)),
		Roster:      roster,
		ResumeLocks: hubcore.NewResumeLocks(),
	})
	hubServer := newHubAppServer(cfg, sources)
	t.Cleanup(func() { _ = hubServer.Shutdown(context.Background()) })
	owner := &sessionOperations{cfg: cfg, sources: sources, server: hubServer, relays: newHubRelay(hubServer, cfg, sources)}
	bound := &boundSessionOperations{
		owner:   owner,
		local:   source,
		binding: appwire.SessionBinding{Ref: "local:" + managerID, InstanceID: managerID, BindingID: "late-watch-binding"},
	}

	// Prove the initial 40-item Watch snapshot genuinely omits Turn A.
	probeUpdates, err := bound.Watch(ctx, appwire.SessionWatchRequest{Ref: workerRef, Events: []string{"communicate"}, Completion: true})
	if err != nil {
		t.Fatal(err)
	}
	var initial appwire.SessionWatchUpdate
	select {
	case initial = <-probeUpdates:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if initial.Snapshot == nil {
		t.Fatal("initial Watch update carried no snapshot")
	}
	if !initial.Snapshot.Thread.Evener.AwaitingAnswer {
		t.Fatalf("initial snapshot AwaitingAnswer = false, want true")
	}
	if got := initial.Snapshot.Thread.Evener.AwaitingAnswerTurnID; got != pausedTurnID {
		t.Fatalf("initial snapshot AwaitingAnswerTurnID = %q, want %q", got, pausedTurnID)
	}
	if initial.Snapshot.LatestExecutionTurnID != lastWakeTurnID {
		t.Fatalf("initial snapshot LatestExecutionTurnID = %q, want %q", initial.Snapshot.LatestExecutionTurnID, lastWakeTurnID)
	}
	for _, turn := range initial.Snapshot.Thread.Turns {
		if turn.ID == pausedTurnID {
			t.Fatalf("fixture setup invalid: paused turn %q still appeared inside the initial 40-item snapshot", pausedTurnID)
		}
	}

	// Register the real Manager completion watch now that Turn A is past the window.
	manager.SetHubClient(bound)
	woke := make(chan struct{}, 8)
	manager.SetNotifyFunc(func() {
		select {
		case woke <- struct{}{}:
		default:
		}
	})
	if _, err := manager.ProcessInput(ctx, "watch worker", nil); err != nil {
		t.Fatal(err)
	}
	armedBefore, err := manager.ListActivityWatches(ctx, appwire.SessionActivityListParams{Ref: "local:" + managerID})
	if err != nil {
		t.Fatal(err)
	}
	if len(armedBefore.Watches) != 1 || armedBefore.Watches[0].State != appwire.SessionWatchStateArmed {
		t.Fatalf("expected 1 armed completion watch before reply, got %+v", armedBefore.Watches)
	}
	watchID := armedBefore.Watches[0].Watch.ID

	// Human replies to the paused worker; worker delivers send_and_end_turn.
	if _, err := worker.ProcessInput(ctx, "use postgres", nil); err != nil {
		t.Fatal(err)
	}
	if worker.AwaitingAnswer() {
		t.Fatal("worker still awaitingAnswer after finishing the reply")
	}

	// The late-registered completion watch must complete cleanly (not end with
	// an observation error) and wake the Manager.
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		page, err := manager.ListActivityWatches(ctx, appwire.SessionActivityListParams{Ref: "local:" + managerID})
		if err != nil {
			t.Fatal(err)
		}
		if acceptanceWatchCompleted(page, watchID) {
			select {
			case <-woke:
			case <-deadline.C:
				t.Fatal("late completion watch completed without waking the Manager")
			}
			return
		}
		for _, row := range page.Watches {
			if row.Watch.ID == watchID && row.State == appwire.SessionWatchStateEnded {
				t.Fatalf("late completion watch %q ended without completing: endReason=%q active=%v", watchID, row.Watch.EndReason, row.Watch.Active)
			}
		}
		select {
		case <-deadline.C:
			t.Fatalf("late completion watch %q did not complete after reply to paused turn %q finished (watches=%+v)", watchID, pausedTurnID, page.Watches)
		case <-ticker.C:
		}
	}
}

// managerModelListStateRoot isolates the controller's ACP profile registry so
// a developer's installed harness cannot decide what these tests observe.
func managerModelListStateRoot(t *testing.T) string {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	return root
}

func writeManagerModelListProfile(t *testing.T, root, id string) {
	t.Helper()
	body := "[[harness]]\nid='" + id + "'\ncommand='/bin/sh'\n"
	if err := os.WriteFile(filepath.Join(root, "acp-harnesses.toml"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

// A Manager's model_list carries the selected host in Harness. A local ACP
// profile sharing that name must not shadow the connected host's catalog,
// while a profile with no connected host of that name still answers empty.
func TestManagerModelListPreservesSelectedHost(t *testing.T) {
	for _, tc := range []struct {
		name       string
		host       string
		profile    string
		wantModels bool
	}{
		{name: "connected host only", host: "remote", wantModels: true},
		{name: "connected host with same-named profile", host: "remote", profile: "remote", wantModels: true},
		{name: "profile only", host: "fixture", profile: "fixture"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := managerModelListStateRoot(t)
			if tc.profile != "" {
				writeManagerModelListProfile(t, root, tc.profile)
			}
			owner, _, remote, caller := managerReadFixture(t)
			remote.models = appwire.ModelListResponse{Data: []appwire.ModelDescriptor{{Provider: "remote-provider", Model: "remote-model"}}}
			models := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{
				Models: &appwire.ModelListParams{Harness: tc.host},
			}).Models
			if models == nil {
				t.Fatal("Manager received no model catalog")
			}
			if tc.wantModels {
				if len(models.Data) != 1 || models.Data[0].Provider != "remote-provider" || models.Data[0].Model != "remote-model" {
					t.Fatalf("selected host catalog = %+v, want remote-provider/remote-model", models.Data)
				}
				if len(remote.modelCalls) != 1 || remote.modelCalls[0].Harness != "" {
					t.Fatalf("connected host calls = %+v, want one resolved-host call", remote.modelCalls)
				}
				return
			}
			if len(models.Data) != 0 {
				t.Fatalf("profile-only catalog = %+v, want empty", models.Data)
			}
			if len(remote.modelCalls) != 0 {
				t.Fatalf("profile-only query reached the connected host: %+v", remote.modelCalls)
			}
		})
	}
}

func TestE2E_ManagerReadinessSavedAttributionAndReplaySSH(t *testing.T) {
	requireLocalhostSSHHubE2E(t)
	provider, err := fakellm.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(provider.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	a, aHuman, b, bHuman, _, bHubID := startManagerReadinessAttachedFixture(ctx, t, provider)
	manager, err := clientRequest[appwire.ThreadStartResponse](ctx, bHuman, appwire.MethodThreadStart, appwire.ThreadStartParams{Harness: "evener", CWD: b.workDir, Model: b.model, Manager: true, LaunchOverrides: &appwire.LaunchConfigLayer{Sandbox: "off"}})
	if err != nil {
		t.Fatal(err)
	}
	managerRef := manager.Thread.Evener.Ref
	t.Cleanup(func() {
		shutdown, stop := context.WithTimeout(context.Background(), 20*time.Second)
		defer stop()
		if _, err := clientRequest[appwire.EmptyResponse](shutdown, bHuman, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: managerRef}); err != nil {
			t.Errorf("B Manager shutdown: %v", err)
		}
	})
	// Calling the existing workflow twice routes both actions through the B
	// Manager's tools. Empty host name selects B-local; the second call crosses
	// B's attached-host registry to A.
	acceptanceRemoteManagerInput(ctx, t, provider, b, b, bHuman, bHuman, managerRef, "", bHubID)
	acceptanceRemoteManagerInput(ctx, t, provider, b, a, bHuman, aHuman, managerRef, "readiness-a", bHubID)
}

// startManagerReadinessAttachedFixture connects the existing two-hub SSH
// fixture in both directions. B's identity comes from its configured store.
func startManagerReadinessAttachedFixture(ctx context.Context, t *testing.T, provider *fakellm.Server) (hubStack, *appwire.Client, hubStack, *appwire.Client, string, string) {
	t.Helper()
	a, aHuman, _, hostDir, bAddr, _ := startManagerAcceptanceSSHFixture(ctx, t, provider)
	tokenBytes, err := os.ReadFile(filepath.Join(hostDir, "state", "auth-token"))
	if err != nil {
		t.Fatal(err)
	}
	b := hubStack{addr: bAddr, token: strings.TrimSpace(string(tokenBytes)), workDir: filepath.Join(hostDir, "workspace"), model: "fake/" + fakellm.ModelID, home: filepath.Join(hostDir, "home")}
	bHuman := b.dialRPC(ctx, t)
	// Add A to B through B's real host registry, with A's private launch roots.
	aState := filepath.Join(a.home, "state", "evener")
	aConfig := filepath.Join(hostDir, "readiness-a.toml")
	if err := os.WriteFile(aConfig, []byte(fmt.Sprintf("addr = %q\nhub_state_root = %q\nrun_dir = %q\nstate_glob = %q\npast_index_db = %q\nplugin_auto_upgrade = false\n", a.addr, aState, filepath.Join(aState, "run"), filepath.Join(aState, "projects", "*"), filepath.Join(aState, "index.db"))), 0600); err != nil {
		t.Fatal(err)
	}
	aWrapper := filepath.Join(hostDir, "bin", "evener-readiness-a")
	if err := os.WriteFile(aWrapper, []byte(fmt.Sprintf("#!/bin/sh\nexport HOME=%s XDG_CONFIG_HOME=%s XDG_STATE_HOME=%s XDG_CACHE_HOME=%s\nexec %s \"$@\"\n", shellquote.RemoteWord(a.home), shellquote.RemoteWord(filepath.Join(a.home, "config")), shellquote.RemoteWord(filepath.Join(a.home, "state")), shellquote.RemoteWord(filepath.Join(a.home, "cache")), shellquote.RemoteWord(filepath.Join(a.binDir, "evener")))), 0700); err != nil {
		t.Fatal(err)
	}
	const hostName = "readiness-a"
	if _, err := hostAddCommittedRow(ctx, bHuman, appwire.HostAddParams{Entry: appwire.HostEntry{Name: hostName, Address: "localhost", EvenerPath: aWrapper, ConfigPath: aConfig, Addr: a.addr}}); err != nil {
		t.Fatal(err)
	}
	awaitHostAttachedWithin(ctx, t, bHuman, hostName, hostDeployAttachTimeout)
	bHubID, err := hubcore.NewHubIdentityStore(filepath.Join(hostDir, "state", "index.db")).HubID()
	if err != nil {
		t.Fatal(err)
	}
	if bHubID == "" {
		t.Fatal("B durable hub identity is empty")
	}
	return a, aHuman, b, bHuman, hostDir, bHubID
}

// The proxy holds only the first real answer-continuation response after the daemon
// produced it. Every other frame, including notifications, can pass. The query
// and response must carry the exact saved execution turns observed by the test.
type readinessContinuationGate struct {
	mu                  sync.RWMutex
	ancestor, candidate string
	entered             chan appwire.ThreadReadResponse
	cancelled           chan appwire.SessionRuntimeCancel
	release             chan struct{}
	settled             chan error
	finished            chan struct{}
	finishOnce          sync.Once
	once                sync.Once
	held                bool
}

func newReadinessContinuationGate() *readinessContinuationGate {
	return &readinessContinuationGate{entered: make(chan appwire.ThreadReadResponse, 1), cancelled: make(chan appwire.SessionRuntimeCancel, 1), release: make(chan struct{}), settled: make(chan error, 1), finished: make(chan struct{})}
}

func (g *readinessContinuationGate) open() { g.once.Do(func() { close(g.release) }) }

// finish ends the proxy's authority to fail the test. A redial that reaches a
// proxy after cleanup started is teardown noise, not a readiness failure, and
// an assertion from its handler goroutine after the test completed panics the
// whole shard ("Fail in goroutine after TestX has completed"). Cleanup closes
// this before any server, so late handlers drop their connections quietly.
func (g *readinessContinuationGate) finish() { g.finishOnce.Do(func() { close(g.finished) }) }

func (g *readinessContinuationGate) setIDs(ancestor, candidate string) {
	g.mu.Lock()
	g.ancestor, g.candidate = ancestor, candidate
	g.mu.Unlock()
}

func (g *readinessContinuationGate) ids() (string, string) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.ancestor, g.candidate
}

func (g *readinessContinuationGate) proxy(t *testing.T, daemon *httptest.Server, manager bool) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		front, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept proxy websocket: %v", err)
			return
		}
		defer front.CloseNow()
		// The proxy must carry the same frames the production transports do.
		// coder/websocket's default read limit is 32KB, but a thread-read
		// response embeds the rendered system prompt and grows with it, so the
		// default closes the connection mid-read once a session's prompt and
		// turns pass it. Match appwire's transport limit (128MB) on both legs.
		const proxyReadLimit = 128 << 20
		front.SetReadLimit(proxyReadLimit)
		headers := http.Header{}
		headers.Set("Authorization", r.Header.Get("Authorization"))
		// The backend is an in-process listener that is already serving when
		// its URL publishes, so a failed handshake there is a transient
		// transport condition under heavy loopback load, not a readiness
		// gap. Retry within a bounded window; on recovery keep the attempt
		// errors visible for diagnosis, and if the window closes fail with
		// every attempt so the cause is not reduced to the last error.
		var back *websocket.Conn
		var dialAttempts []string
		dialDeadline := time.Now().Add(5 * time.Second)
		for {
			conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(daemon.URL, "http"), &websocket.DialOptions{HTTPClient: daemon.Client(), HTTPHeader: headers})
			if err == nil {
				back = conn
				break
			}
			dialAttempts = append(dialAttempts, err.Error())
			if ctx.Err() != nil || time.Now().After(dialDeadline) {
				select {
				case <-g.finished:
				default:
					t.Errorf("dial daemon websocket after %d attempts: %s", len(dialAttempts), strings.Join(dialAttempts, "; "))
				}
				return
			}
			select {
			case <-ctx.Done():
			case <-g.finished:
				// The test is over; this late redial is teardown noise.
				return
			case <-time.After(200 * time.Millisecond):
			}
		}
		if len(dialAttempts) > 0 {
			t.Logf("backend dial recovered after transient handshake failures: %s", strings.Join(dialAttempts, "; "))
		}
		defer back.CloseNow()
		back.SetReadLimit(proxyReadLimit)
		var pending sync.Map // AppWire request ID -> real continuation query, only for this socket.
		var invoke sync.Map  // Negative reverse request ID -> specific continuation operation.
		var forwarding sync.WaitGroup
		forward := func(src, dst *websocket.Conn, requests bool) {
			defer forwarding.Done()
			for {
				kind, frame, err := src.Read(ctx)
				if err != nil {
					cancel()
					return
				}
				var msg appwire.Message
				if err := json.Unmarshal(frame, &msg); err != nil {
					t.Errorf("proxy decoded frame: %v", err)
					cancel()
					return
				}
				ancestor, candidate := g.ids()
				if requests && msg.Request != nil && (msg.Request.Method == appwire.MethodThreadRead || msg.Request.Method == appwire.MethodThreadHistoryRead) {
					var read appwire.ThreadReadParams
					if err := json.Unmarshal(msg.Request.Params, &read); err == nil && read.AnswerContinuation != nil && read.AnswerContinuation.AncestorTurnID == ancestor && read.AnswerContinuation.CandidateTurnID == candidate {
						pending.Store(msg.IDString(), true)
					}
				}
				if manager && !requests && msg.Request != nil {
					if msg.Request.Method == appwire.MethodRuntimeSessionInvoke {
						var operation appwire.SessionRuntimeRequest
						if json.Unmarshal(msg.Request.Params, &operation) == nil && operation.Operation != nil && operation.Operation.Read != nil {
							query := operation.Operation.Read.AnswerContinuation
							if query != nil && query.AncestorTurnID == ancestor && query.CandidateTurnID == candidate {
								invoke.Store(msg.Request.ID.Int64(), operation.BindingID)
							}
						}
					}
					if msg.Request.Method == appwire.MethodRuntimeSessionCancel {
						var p appwire.SessionRuntimeCancel
						if json.Unmarshal(msg.Request.Params, &p) == nil {
							if binding, ok := invoke.LoadAndDelete(p.RequestID); ok && binding == p.BindingID {
								g.cancelled <- p
							}
						}
					}
				}
				if !requests && msg.Response != nil {
					if _, ok := pending.LoadAndDelete(msg.IDString()); ok {
						var read appwire.ThreadReadResponse
						raw, ok := msg.Response.Result.(json.RawMessage)
						if !ok || json.Unmarshal(raw, &read) != nil || read.AnswerContinuation == nil || read.AnswerContinuation.AncestorTurnID != ancestor || read.AnswerContinuation.CandidateTurnID != candidate || !read.AnswerContinuation.Matches {
							t.Errorf("daemon returned no matching real continuation verdict: %+v", read.AnswerContinuation)
							cancel()
							return
						}
						g.mu.Lock()
						hold := !g.held
						g.held = true
						g.mu.Unlock()
						if !hold {
							if err := dst.Write(ctx, kind, frame); err != nil {
								cancel()
								return
							}
							continue
						}
						g.entered <- read
						forwarding.Go(func() {
							<-g.release
							writeCtx, stop := context.WithTimeout(context.Background(), 3*time.Second) // Teardown tripwire for an unresponsive transport peer.
							defer stop()
							g.settled <- dst.Write(writeCtx, kind, frame)
						})
						continue
					}
				}
				if err := dst.Write(ctx, kind, frame); err != nil {
					cancel()
					return
				}
			}
		}
		forwarding.Add(2)
		go forward(front, back, true)
		go forward(back, front, false)
		<-ctx.Done()
		// Only the test releases the held response: a canceled request
		// must not accidentally turn the gate into a successful reply.
		forwarding.Wait()
	}))
}

type readinessWorkerProvider struct {
	mu   sync.Mutex
	step int
}

func (*readinessWorkerProvider) Name() string { return "openai" }
func (*readinessWorkerProvider) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}
func (p *readinessWorkerProvider) Complete(_ context.Context, request llm.Request) (llm.Response, error) {
	if len(request.Tools) == 0 { // Session naming is a separate external model call.
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "READINESS-WORKER-NAME"}}}}, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.step++
	if p.step == 1 {
		return activityRelayTool("ask_user", map[string]any{"questions": []any{map[string]any{"question": "READINESS-QUESTION", "options": []any{map[string]any{"label": "Yes", "description": "continue"}, map[string]any{"label": "No", "description": "stop"}}}}}), nil
	}
	return activityRelayTool("communicate", map[string]any{"content": "READINESS-DONE", "next": "send_and_end_turn"}), nil
}

type readinessManagerProvider struct {
	ref           string
	mu            sync.Mutex
	step          int
	clearID       string
	clearConsumed bool
}

func (*readinessManagerProvider) Name() string { return "openai" }
func (*readinessManagerProvider) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}
func (p *readinessManagerProvider) Complete(_ context.Context, request llm.Request) (llm.Response, error) {
	if len(request.Tools) == 0 {
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "READINESS-MANAGER-NAME"}}}}, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.step++
	if p.step == 1 {
		return activityRelayTool("job_watch", map[string]any{"operation": "create", "hub": map[string]any{"ref": p.ref, "events": []string{"question"}, "completion": true}}), nil
	}
	if p.clearID != "" && !p.clearConsumed {
		p.clearConsumed = true
		return activityRelayTool("job_watch", map[string]any{"operation": "clear", "watch_id": p.clearID}), nil
	}
	return activityRelayTool("communicate", map[string]any{"content": "READINESS-MANAGER-REST", "next": "send_and_end_turn"}), nil
}

// Both daemons, sessions, mutation admission, watch journal and history belong
// to Evener. Only the external model and external WebSocket transport are scripted.
type readinessInterruptionFixture struct {
	ctx                   context.Context
	worker, manager       *agent.Session
	workerDaemon          *daemonserver.Server
	workerRef, managerRef string
	workerProvider        *readinessWorkerProvider
	managerProvider       *readinessManagerProvider
	human                 *appwire.Client
	gate                  *readinessContinuationGate
}

func newReadinessInterruptionFixture(t *testing.T) *readinessInterruptionFixture {
	t.Helper()
	// Tripwire for fixture startup, question/answer execution and the existing
	// two-second operation budget plus recovery spacing, not a pacing mechanism.
	ctx, cancel := context.WithTimeout(t.Context(), 18*time.Second)
	workerProvider, managerProvider := &readinessWorkerProvider{}, &readinessManagerProvider{}
	newSession := func(adapter llm.ProviderAdapter, manager bool) *agent.Session {
		t.Helper()
		client := llm.NewClient()
		client.Register(adapter)
		working := t.TempDir()
		session, err := agent.NewSession(client, provider.NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(working), agent.SessionConfig{StateDir: t.TempDir(), Sandbox: "off", Manager: manager})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(session.Close)
		return session
	}
	worker, manager := newSession(workerProvider, false), newSession(managerProvider, true)
	workerRef, managerRef := "local:"+worker.ID(), "local:"+manager.ID()
	managerProvider.ref = workerRef
	gate := newReadinessContinuationGate()
	makeDaemon := func(session *agent.Session, ref string, manager bool) (*daemonserver.Server, *httptest.Server) {
		t.Helper()
		daemon := daemonserver.NewServer(daemonserver.ServerConfig{HubToken: "test-token"})
		t.Cleanup(daemon.Close)
		identity, err := daemonserver.PrepareAppIdentityForRef("local", session.ID(), ref, session.TranscriptPath())
		if err != nil {
			t.Fatal(err)
		}
		daemon.ReplaceAppIdentity(identity.WithBootGeneration("7@readiness"), nil)
		daemon.UpdateSessionInfo(session.ID(), "", "")
		daemon.SetState("idle")
		daemon.SetSessionTools(func() *agent.Session { return session })
		daemon.SetThreadWatchesListFunc(session.ListActivityWatches)
		daemon.WireTranscriptHistory(session)
		session.ConsumeEventsLossless(func(ev events.SessionEvent) { daemonserver.BridgeEvent(daemon, ev, nil) }, func() {})
		if !manager {
			daemon.SetRetrySafeTurnFunctions(daemonserver.RetrySafeTurnFunctions{Start: session.AcceptClientMutationStart, StartAs: session.AcceptClientMutationStartAs})
		}
		daemon.SetNotesHumanSetFunc(session.SetHumanNote)
		daemon.SetUrlsRemoveFunc(session.RemoveSessionURL)
		httpServer := httptest.NewServer(http.HandlerFunc(daemon.AppServer().ServeWebSocket))
		t.Cleanup(httpServer.Close)
		return daemon, httpServer
	}
	workerDaemon, workerHTTP := makeDaemon(worker, workerRef, false)
	_, managerHTTP := makeDaemon(manager, managerRef, true)
	workerProxy := gate.proxy(t, workerHTTP, false)
	t.Cleanup(workerProxy.Close)
	managerProxy := gate.proxy(t, managerHTTP, true)
	t.Cleanup(managerProxy.Close)
	// LIFO cleanup must release any held frame before either proxy closes.
	t.Cleanup(gate.open)
	// Registered after the proxy cleanups, so it runs before them: a handler
	// still mid-dial must learn the test is over before Close waits on it.
	t.Cleanup(gate.finish)
	entries := []appsource.LocalDaemonEntry{}
	for _, current := range []struct {
		session  *agent.Session
		ref, url string
		manager  bool
	}{{worker, workerRef, workerProxy.URL, false}, {manager, managerRef, managerProxy.URL, true}} {
		entry := rendezvous.Entry{Protocol: appwire.ProtocolVersion, Endpoint: current.url, SourceID: "local", ThreadID: current.session.ID(), SessionID: current.session.ID(), WorkspaceRef: current.ref, InstanceID: current.session.ID(), HubToken: "test-token"}
		entries = append(entries, appsource.LocalDaemonEntry{Entry: entry, SessionID: current.session.ID(), Manager: current.manager})
	}
	source := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry { return entries }, workerHTTP.Client())
	sources := appsource.NewRegistry()
	sources.Add(source)
	cfg := testWebConfig(t, hubcore.WebConfig{
		HubID: "hub-test",
		Roster: hubcore.NewRosterWithEntries(
			hubcore.LiveEntry{Entry: entries[0].Entry, SessionID: worker.ID(), Status: "active"}, hubcore.LiveEntry{Entry: entries[1].Entry, SessionID: manager.ID(), Status: "active", Manager: true}),
	})
	web := NewWebServer(cfg)
	hub := newHubAppServerWithNavigation(cfg, sources, web.navigation, web.resolveTopLevelSessionRef)
	t.Cleanup(func() {
		shutdown, done := context.WithTimeout(context.Background(), 5*time.Second) // Teardown tripwire independent of test's expired operation context.
		defer done()
		if err := hub.Shutdown(shutdown); err != nil {
			t.Errorf("hub shutdown: %v", err)
		}
	})
	hubHTTP := httptest.NewServer(http.HandlerFunc(hub.ServeWebSocket))
	t.Cleanup(hubHTTP.Close)
	var workers sync.WaitGroup
	life, stop := context.WithCancel(ctx)
	startSessionTools(life, sources, func(f func()) { workers.Go(f) })
	t.Cleanup(func() { stop(); workers.Wait(); cancel() })
	human := dialHubRPC(t, hubHTTP)
	t.Cleanup(func() { _ = human.Close() })
	if _, err := human.Initialize(ctx, appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}); err != nil {
		t.Fatal(err)
	}
	if _, err := human.ThreadRead(ctx, appwire.ThreadReadParams{Ref: workerRef, Subscribe: true}); err != nil {
		t.Fatal(err)
	}
	return &readinessInterruptionFixture{ctx: ctx, worker: worker, manager: manager, workerDaemon: workerDaemon, workerRef: workerRef, managerRef: managerRef, workerProvider: workerProvider, managerProvider: managerProvider, human: human, gate: gate}
}

func (f *readinessInterruptionFixture) prepare(t *testing.T) string {
	t.Helper()
	if _, err := f.worker.ProcessInput(f.ctx, "READINESS-WORKER", nil); err != nil {
		t.Fatalf("question turn: %v", err)
	}
	if question, _ := f.worker.PendingAskSnapshot(); question == nil {
		t.Fatalf("real worker did not ask a question: provider steps=%d session state=%s", f.workerProvider.step, f.worker.State())
	}
	if _, err := f.manager.ProcessInput(f.ctx, "READINESS-WATCH", nil); err != nil {
		t.Fatalf("manager registration turn: %v", err)
	}
	watches, err := f.human.ThreadWatchesList(f.ctx, appwire.SessionActivityListParams{Ref: f.managerRef})
	if err != nil {
		t.Fatal(err)
	}
	watchID := ""
	for _, row := range watches.Watches {
		if row.State == appwire.SessionWatchStateArmed && row.Watch.Target == f.workerRef {
			watchID = row.Watch.ID
		}
	}
	if watchID == "" {
		t.Fatalf("no armed real Manager watch: %+v", watches.Watches)
	}
	// A real human turn/start admits the answer into the worker's mutation
	// journal; ProcessClientMutationStart executes that exact accepted input.
	return watchID
}

func (f *readinessInterruptionFixture) answer(t *testing.T) (string, string) {
	t.Helper()
	turns, err := readTranscriptTurns(f.ctx, f.human, f.workerRef, "")
	if err != nil {
		t.Fatal(err)
	}
	question := ""
	for _, turn := range turns {
		for _, item := range turn.Items {
			if item.ToolName == "ask_user" {
				question = turn.ID
			}
		}
	}
	if question == "" {
		t.Fatalf("question turn missing from saved history: %+v", turns)
	}
	answer, err := f.human.TurnStart(f.ctx, appwire.TurnStartParams{Ref: f.workerRef, ClientMutationID: newMutationID(t), ExpectedInstanceID: f.worker.ID(), Input: []appwire.InputItem{{Type: "text", Text: "READINESS-ANSWER"}}})
	if err != nil || answer.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("real answer admission=%+v err=%v", answer, err)
	}
	f.gate.setIDs(question, answer.Receipt.TurnID)
	if _, ran, err := f.worker.ProcessClientMutationStart(f.ctx, nil); err != nil || !ran {
		t.Fatalf("real admitted answer execution ran=%v err=%v", ran, err)
	}
	turns, err = readTranscriptTurns(f.ctx, f.human, f.workerRef, "")
	if err != nil {
		t.Fatal(err)
	}
	savedAnswer := false
	for _, turn := range turns {
		if turn.ID != answer.Receipt.TurnID {
			continue
		}
		for _, item := range turn.Items {
			if item.Text == "READINESS-ANSWER" {
				savedAnswer = true
			}
		}
	}
	if !savedAnswer || question == answer.Receipt.TurnID {
		t.Fatalf("admitted answer not saved as separate execution turn: question=%s receipt=%s", question, answer.Receipt.TurnID)
	}
	if !workerTerminalAccepted(turns, "READINESS-DONE") {
		t.Fatal("worker has no real accepted terminal result")
	}
	return question, answer.Receipt.TurnID
}

func (f *readinessInterruptionFixture) watch(t *testing.T, id string) appwire.SessionWatchesResponse {
	t.Helper()
	watches, err := f.human.ThreadWatchesList(f.ctx, appwire.SessionActivityListParams{Ref: f.managerRef})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range watches.Watches {
		if row.Watch.ID == id && row.Watch.Target != f.workerRef {
			t.Fatalf("watch target changed: %+v", row)
		}
	}
	return watches
}

func (f *readinessInterruptionFixture) awaitGate(t *testing.T) {
	t.Helper()
	select {
	case read := <-f.gate.entered:
		if read.AnswerContinuation == nil || !read.AnswerContinuation.Matches || read.Thread.Evener.Ref != f.workerRef || read.Thread.Evener.InstanceID != f.worker.ID() || read.BootGeneration != "7@readiness" {
			t.Fatalf("daemon continuation verdict or bound generation: verdict=%+v ref=%s instance=%s boot=%s", read.AnswerContinuation, read.Thread.Evener.Ref, read.Thread.Evener.InstanceID, read.BootGeneration)
		}
	case <-f.ctx.Done():
		t.Fatalf("real continuation response never entered gate: %v", f.ctx.Err())
	}
}

func (f *readinessInterruptionFixture) awaitEnded(t *testing.T, id string) appwire.SessionWatch {
	t.Helper()
	for {
		for _, row := range f.watch(t, id).Watches {
			if row.Watch.ID == id && row.State == appwire.SessionWatchStateEnded && !row.Watch.Active {
				if row.OwnerRef != f.managerRef || row.SourceRef != f.managerRef || row.Watch.Target != f.workerRef {
					t.Fatalf("terminal watch changed owner or target: %+v", row)
				}
				return row
			}
		}
		select {
		case <-f.ctx.Done():
			t.Fatalf("real watch %s did not end: %v", id, f.ctx.Err())
		case <-time.After(10 * time.Millisecond): // State API has no settlement notification channel.
		}
	}
}

func (f *readinessInterruptionFixture) awaitCancelFrame(t *testing.T) {
	t.Helper()
	select {
	case cancel := <-f.gate.cancelled:
		if cancel.BindingID == "" || cancel.RequestID >= 0 {
			t.Fatalf("invalid cancellation of correlated reverse request: %+v", cancel)
		}
	case <-f.ctx.Done():
		t.Fatalf("in-flight continuation reverse request was not canceled: %v", f.ctx.Err())
	}
}

func (f *readinessInterruptionFixture) lateAndHuman(t *testing.T, id string, reason string) {
	t.Helper()
	f.gate.open()
	select {
	case <-f.gate.settled: // The real late frame may be rejected or ignored after cancellation.
	case <-f.ctx.Done():
		t.Fatalf("late real transport frame did not settle: %v", f.ctx.Err())
	}
	row := f.awaitEnded(t, id)
	if row.Watch.EndReason != reason || (reason != "completed" && acceptanceWatchCompleted(f.watch(t, id), id)) {
		t.Fatalf("late response resurrected or completed watch: %+v", row)
	}
	// A real human note mutation produces a content-bearing, NEW target update.
	// An older buffered frame cannot carry this note.
	const note = "READINESS-HUMAN-AFTER"
	changed, err := f.human.NotesHumanSet(f.ctx, appwire.NotesHumanSetParams{Ref: f.workerRef, ClientMutationID: newMutationID(t), ExpectedInstanceID: f.worker.ID(), Note: note})
	if err != nil || changed.Receipt.Disposition != appwire.MutationDispositionApplied || changed.Note != note {
		t.Fatalf("real later target note mutation=%+v err=%v", changed, err)
	}
	for {
		select {
		case notification := <-f.human.Notifications():
			if notification.Method == appwire.NotifyEvenerNotesUpdated {
				var update appwire.NotesUpdatedParams
				if err := json.Unmarshal(notification.Params, &update); err != nil {
					t.Fatal(err)
				}
				if update.Ref == f.workerRef && update.HumanNote == note {
					read, err := f.human.ThreadRead(f.ctx, appwire.ThreadReadParams{Ref: f.workerRef})
					if err != nil {
						t.Fatal(err)
					}
					if read.Thread.Evener.HumanNote != note {
						t.Fatalf("human read after notification lacks committed note: %q", read.Thread.Evener.HumanNote)
					}
					if latest := f.awaitEnded(t, id); latest.Watch.EndReason != reason {
						t.Fatalf("late completion changed durable watch: %+v", latest)
					}
					return
				}
			}
		case <-f.ctx.Done():
			t.Fatalf("human lost live subscribed update or read: %v", f.ctx.Err())
		}
	}
}

func TestManagerReadinessInterruptionCallerCancel(t *testing.T) {
	f := newReadinessInterruptionFixture(t)
	id := f.prepare(t)
	f.answer(t)
	f.awaitGate(t)
	f.managerProvider.mu.Lock()
	f.managerProvider.clearID = id
	f.managerProvider.mu.Unlock()
	if _, err := f.manager.ProcessInput(f.ctx, "READINESS-CLEAR", nil); err != nil {
		t.Fatalf("clear via real Manager tool: %v", err)
	}
	f.awaitCancelFrame(t)
	row := f.awaitEnded(t, id)
	if row.Watch.EndReason != "cleared" {
		t.Fatalf("watch clear did not cancel intended observation: %+v", row)
	}
	f.lateAndHuman(t, id, row.Watch.EndReason)
}

func TestManagerReadinessInterruptionDeadline(t *testing.T) {
	f := newReadinessInterruptionFixture(t)
	id := f.prepare(t)
	// The answer can trigger the lookup before its response reaches the gate.
	// Start before admission so the lower bound includes the full read budget.
	started := time.Now()
	f.answer(t)
	f.awaitGate(t)
	f.awaitCancelFrame(t)
	row := f.awaitEnded(t, id)
	if elapsed := time.Since(started); elapsed < 2*time.Second {
		t.Fatalf("existing two-second operation budget did not expire: %v", elapsed)
	}
	// Only the first real response is held. The original watch must retry the
	// same saved-answer verdict after correlated cancellation, not re-register.
	if row.Watch.EndReason != "completed" || !acceptanceWatchCompleted(f.watch(t, id), id) {
		t.Fatalf("deadline lost original completion watch: %+v", row)
	}
	f.lateAndHuman(t, id, row.Watch.EndReason)
}

func TestManagerReadinessInterruptionHealthyControl(t *testing.T) {
	f := newReadinessInterruptionFixture(t)
	watchID := f.prepare(t)
	question, answer := f.answer(t)
	ancestor, candidate := f.gate.ids()
	if ancestor != question || candidate != answer {
		t.Fatalf("correlated request=%s/%s saved turns=%s/%s", ancestor, candidate, question, answer)
	}
	select {
	case read := <-f.gate.entered:
		if read.AnswerContinuation == nil || !read.AnswerContinuation.Matches {
			t.Fatalf("real continuation verdict: %+v", read.AnswerContinuation)
		}
	case <-f.ctx.Done():
		t.Fatalf("continuation response never entered gate: %v", f.ctx.Err())
	}
	f.gate.open()
	select {
	case err := <-f.gate.settled:
		if err != nil {
			t.Fatalf("healthy real response transport: %v", err)
		}
	case <-f.ctx.Done():
		t.Fatal("healthy response transport did not settle")
	}
	for !acceptanceWatchCompleted(f.watch(t, watchID), watchID) {
		select {
		case <-f.ctx.Done():
			t.Fatal("healthy answer completion did not end watch")
		case <-time.After(10 * time.Millisecond): // No public watch-settlement channel; bounded state-read tripwire.
		}
	}
}

func TestE2E_ManagerReadinessOwnHubFirstInputSSH(t *testing.T) {
	requireLocalhostSSHHubE2E(t)
	provider, err := fakellm.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(provider.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	a, aHuman, _, hostDir, bAddr, _ := startManagerAcceptanceSSHFixture(ctx, t, provider)

	bToken, err := os.ReadFile(hostDir + "/state/auth-token")
	if err != nil {
		t.Fatal(err)
	}
	b := hubStack{addr: bAddr, token: strings.TrimSpace(string(bToken)), workDir: hostDir + "/workspace", model: "fake/" + fakellm.ModelID}
	bHuman := b.dialRPC(ctx, t)
	// Reverse-attach B to the already-running A through B's actual host registry.
	// This wrapper pins A's private HOME/XDG roots; explicit hub config keeps
	// bootstrap and authentication on A's fixture-owned state root.
	aStateRoot := filepath.Join(a.home, "state", "evener")
	aAuthToken := filepath.Join(aStateRoot, "auth-token")
	if _, err := os.Stat(aAuthToken); err != nil {
		t.Fatalf("A fixture auth token at %s: %v", aAuthToken, err)
	}
	aHostConfig := filepath.Join(hostDir, "a-hub.toml")
	if err := os.WriteFile(aHostConfig, []byte(fmt.Sprintf("addr = %q\nhub_state_root = %q\nrun_dir = %q\nstate_glob = %q\npast_index_db = %q\nplugin_auto_upgrade = false\n", a.addr, aStateRoot, filepath.Join(aStateRoot, "run"), filepath.Join(aStateRoot, "projects", "*"), filepath.Join(aStateRoot, "index.db"))), 0o600); err != nil {
		t.Fatal(err)
	}
	aWrapper := filepath.Join(hostDir, "bin", "evener-a")
	if err := os.WriteFile(aWrapper, []byte(fmt.Sprintf("#!/bin/sh\nexport HOME=%s XDG_CONFIG_HOME=%s XDG_STATE_HOME=%s XDG_CACHE_HOME=%s\nexec %s \"$@\"\n", shellquote.RemoteWord(a.home), shellquote.RemoteWord(filepath.Join(a.home, "config")), shellquote.RemoteWord(filepath.Join(a.home, "state")), shellquote.RemoteWord(filepath.Join(a.home, "cache")), shellquote.RemoteWord(filepath.Join(a.binDir, "evener")))), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := hostAddCommittedRow(ctx, bHuman, appwire.HostAddParams{Entry: appwire.HostEntry{
		Name: "readiness-a", Address: "localhost", EvenerPath: aWrapper,
		ConfigPath: aHostConfig, Addr: a.addr,
	}}); err != nil {
		t.Fatalf("B add A through host registry: %v", err)
	}
	awaitHostAttachedWithin(ctx, t, bHuman, "readiness-a", hostDeployAttachTimeout)

	localTarget, err := clientRequest[appwire.ThreadStartResponse](ctx, bHuman, appwire.MethodThreadStart, appwire.ThreadStartParams{Harness: "evener", CWD: b.workDir, Model: b.model})
	if err != nil {
		t.Fatal(err)
	}
	localRef := localTarget.Thread.Evener.Ref
	t.Cleanup(func() {
		shutdown, stop := context.WithTimeout(context.Background(), 20*time.Second)
		defer stop()
		if _, err := clientRequest[appwire.EmptyResponse](shutdown, bHuman, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: localRef}); err != nil {
			t.Errorf("B-local target shutdown: %v", err)
		}
	})
	remoteTarget, err := clientRequest[appwire.ThreadStartResponse](ctx, aHuman, appwire.MethodThreadStart, appwire.ThreadStartParams{Harness: "evener", CWD: a.workDir, Model: a.model})
	if err != nil {
		t.Fatal(err)
	}
	remoteParsed, err := appwire.ParseRef(remoteTarget.Thread.Evener.Ref)
	if err != nil {
		t.Fatal(err)
	}
	remoteRef := (appwire.Ref{SourceID: "readiness-a", ThreadID: remoteParsed.ThreadID}).String()
	t.Cleanup(func() {
		shutdown, stop := context.WithTimeout(context.Background(), 20*time.Second)
		defer stop()
		if _, err := clientRequest[appwire.EmptyResponse](shutdown, aHuman, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: remoteTarget.Thread.Evener.Ref}); err != nil {
			t.Errorf("A target shutdown: %v", err)
		}
	})

	const opening = "READINESS-OWN-HUB-B-FIRST-INPUT"
	manager, err := clientRequest[appwire.ThreadStartResponse](ctx, bHuman, appwire.MethodThreadStart, appwire.ThreadStartParams{
		Harness: "evener", CWD: b.workDir, Model: b.model, Manager: true,
		LaunchOverrides: &appwire.LaunchConfigLayer{Sandbox: "off"},
		Input:           []appwire.InputItem{{Type: "text", Text: opening}},
	})
	if err != nil {
		t.Fatal(err)
	}
	managerRef := manager.Thread.Evener.Ref
	t.Cleanup(func() {
		shutdown, stop := context.WithTimeout(context.Background(), 20*time.Second)
		defer stop()
		if _, err := clientRequest[appwire.EmptyResponse](shutdown, bHuman, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: managerRef}); err != nil {
			t.Errorf("B Manager shutdown: %v", err)
		}
	})
	call, err := provider.Next(ctx.Done())
	if err != nil || !call.Contains(opening) || !managerRequestHasTool(call, "job_list") {
		t.Fatalf("B Manager first provider request: call=%v err=%v", call, err)
	}
	call.RespondToolCall("job_list", map[string]any{"hub": map[string]any{"mode": "discovery"}})
	call, err = provider.Next(ctx.Done())
	if err != nil || !call.Contains(opening) {
		t.Fatalf("B discovery provider request: call=%v err=%v", call, err)
	}
	var discovery appwire.SessionOperationResponse
	if !managerToolResult(call, &discovery) || discovery.Discover == nil {
		t.Fatalf("B discovery: result=%+v refusal=%s", discovery, managerToolRefusal(call))
	}
	foundLocal, foundRemote := false, false
	for _, row := range discovery.Discover.Threads.Data {
		foundLocal = foundLocal || row.Evener.Ref == localRef
		foundRemote = foundRemote || row.Evener.Ref == remoteRef
	}
	if !foundLocal || !foundRemote {
		t.Fatalf("B discovery did not include both intended targets: local=%t remote=%t threads=%+v", foundLocal, foundRemote, discovery.Discover.Threads.Data)
	}
	for _, target := range []string{localRef, remoteRef} {
		call.RespondToolCall("job_status", map[string]any{"hub": map[string]any{"ref": target}})
		call, err = provider.Next(ctx.Done())
		if err != nil || !call.Contains(opening) {
			t.Fatalf("B target read provider request %s: call=%v err=%v", target, call, err)
		}
		var read appwire.SessionOperationResponse
		if !managerToolResult(call, &read) || read.Read == nil || read.Read.Thread.Evener.Ref != target || read.Actor.Kind != "manager" || read.Actor.ManagerRef != managerRef {
			t.Fatalf("B Manager read target %s: result=%+v refusal=%s", target, read, managerToolRefusal(call))
		}
	}
	call.RespondToolCall("communicate", communicateArgs("B targets read"))
	turns, err := readTranscriptTurns(ctx, bHuman, managerRef, "")
	if err != nil {
		t.Fatal(err)
	}
	assertSavedManagerResults(t, turns, managerRef,
		map[string]string{localRef: localTarget.Thread.Evener.InstanceID, remoteRef: remoteTarget.Thread.Evener.InstanceID},
		map[string]string{localRef: localTarget.Thread.Evener.InstanceID, remoteRef: remoteTarget.Thread.Evener.InstanceID})
}

func TestE2E_ManagerReadinessOwnHubFirstInput(t *testing.T) {
	provider, err := fakellm.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(provider.Close)
	stack := startHubStack(t, provider)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	human := stack.dialRPC(ctx, t)
	const firstInput = "READINESS-OWN-HUB-FIRST-INPUT"
	started, err := clientRequest[appwire.ThreadStartResponse](ctx, human, appwire.MethodThreadStart, appwire.ThreadStartParams{
		Harness: "evener", CWD: stack.workDir, Model: stack.model, Manager: true,
		LaunchOverrides: &appwire.LaunchConfigLayer{Sandbox: "off"},
		Input:           []appwire.InputItem{{Type: "text", Text: firstInput}},
	})
	if err != nil {
		t.Fatal(err)
	}
	managerRef := started.Thread.Evener.Ref
	t.Cleanup(func() {
		shutdown, done := context.WithTimeout(context.Background(), 20*time.Second)
		defer done()
		if _, err := clientRequest[appwire.EmptyResponse](shutdown, human, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: managerRef}); err != nil {
			t.Errorf("Manager shutdown: %v", err)
		}
	})
	call, err := provider.Next(ctx.Done())
	if err != nil || !call.Contains(firstInput) || !managerRequestHasTool(call, "job_list") {
		t.Fatalf("first Manager provider request: call=%v err=%v", call, err)
	}
	call.RespondToolCall("job_list", map[string]any{"hub": map[string]any{"mode": "discovery"}})
	call, err = provider.Next(ctx.Done())
	if err != nil || !call.Contains(firstInput) {
		t.Fatalf("discovery result provider request: call=%v err=%v", call, err)
	}
	var discovery appwire.SessionOperationResponse
	if !managerToolResult(call, &discovery) || discovery.Discover == nil {
		t.Fatalf("Manager discovery through its own hub: result=%+v refusal=%s", discovery, managerToolRefusal(call))
	}
	foundSelf := false
	for _, row := range discovery.Discover.Threads.Data {
		if row.Evener.Ref == managerRef {
			foundSelf = true
		}
	}
	if !foundSelf {
		t.Fatalf("B-hub discovery omitted the Manager hosted on B: %+v", discovery.Discover)
	}
	call.RespondToolCall("job_status", map[string]any{"hub": map[string]any{"ref": managerRef}})
	call, err = provider.Next(ctx.Done())
	if err != nil || !call.Contains(firstInput) {
		t.Fatalf("read result provider request: call=%v err=%v", call, err)
	}
	var read appwire.SessionOperationResponse
	if !managerToolResult(call, &read) || read.Read == nil || read.Read.Thread.Evener.Ref != managerRef || read.Actor.Kind != "manager" || read.Actor.ManagerRef != managerRef {
		t.Fatalf("Manager read through B's hub: result=%+v refusal=%s", read, managerToolRefusal(call))
	}
	call.RespondToolCall("communicate", communicateArgs("own hub read"))
	turns, err := readTranscriptTurns(ctx, human, managerRef, "")
	if err != nil {
		t.Fatal(err)
	}
	assertSavedManagerResults(t, turns, managerRef,
		map[string]string{managerRef: started.Thread.Evener.InstanceID},
		map[string]string{managerRef: started.Thread.Evener.InstanceID})
}

func assertSavedManagerResults(t *testing.T, turns []appwire.Turn, managerRef string, discoveryTargets, readTargets map[string]string) {
	t.Helper()
	resultsByTool := make(map[string][]appwire.SessionOperationResponse)
	for _, turn := range turns {
		calls := make(map[string]appwire.ThreadItem)
		for _, item := range turn.Items {
			if item.ToolName == "job_list" || item.ToolName == "job_status" {
				if item.CallID == "" {
					t.Fatalf("saved %s item has no CallID: %+v", item.ToolName, item)
				}
				if item.ArgumentsJSON != "" {
					calls[item.CallID] = item
				}
			}
		}
		for _, result := range turn.Items {
			call, ok := calls[result.CallID]
			if !ok || result.ToolName != call.ToolName || result.Output == "" {
				continue
			}
			var response appwire.SessionOperationResponse
			if err := json.Unmarshal([]byte(result.Output), &response); err != nil {
				t.Fatalf("decode saved %s result for CallID %q: %v; output=%q", call.ToolName, result.CallID, err, result.Output)
			}
			resultsByTool[call.ToolName] = append(resultsByTool[call.ToolName], response)
		}
	}

	discoveries := resultsByTool["job_list"]
	if len(discoveries) != 1 || discoveries[0].Discover == nil || discoveries[0].Actor.Kind != "manager" || discoveries[0].Actor.ManagerRef != managerRef {
		t.Fatalf("saved discovery result count/actor/payload = %+v, want one Manager discovery", discoveries)
	}
	found := make(map[string]string)
	for _, thread := range discoveries[0].Discover.Threads.Data {
		if _, wanted := discoveryTargets[thread.Evener.Ref]; wanted {
			if _, duplicate := found[thread.Evener.Ref]; duplicate {
				t.Fatalf("saved discovery duplicated target %q", thread.Evener.Ref)
			}
			found[thread.Evener.Ref] = thread.Evener.InstanceID
		}
	}
	for ref, instanceID := range discoveryTargets {
		if instanceID == "" || found[ref] != instanceID {
			t.Fatalf("saved discovery target %q instance=%q, want %q; payload=%+v", ref, found[ref], instanceID, discoveries[0].Discover.Threads.Data)
		}
	}

	reads := resultsByTool["job_status"]
	if len(reads) != len(readTargets) {
		t.Fatalf("saved read result count=%d, want %d: %+v", len(reads), len(readTargets), reads)
	}
	readInstances := make(map[string]string)
	for _, response := range reads {
		if response.Read == nil || response.Actor.Kind != "manager" || response.Actor.ManagerRef != managerRef {
			t.Fatalf("saved read result has wrong payload/actor: %+v", response)
		}
		thread := response.Read.Thread
		if _, wanted := readTargets[thread.Evener.Ref]; !wanted {
			t.Fatalf("saved read returned unexpected target %q: %+v", thread.Evener.Ref, response)
		}
		if _, duplicate := readInstances[thread.Evener.Ref]; duplicate {
			t.Fatalf("saved read duplicated target %q", thread.Evener.Ref)
		}
		readInstances[thread.Evener.Ref] = thread.Evener.InstanceID
	}
	for ref, instanceID := range readTargets {
		if instanceID == "" || readInstances[ref] != instanceID {
			t.Fatalf("saved read target %q instance=%q, want %q", ref, readInstances[ref], instanceID)
		}
	}
}

func managerRequestHasTool(call *fakellm.Call, wanted string) bool {
	return requestToolFunction(call, wanted) != nil
}

func requestToolFunction(call *fakellm.Call, wanted string) map[string]any {
	tools, _ := call.Body["tools"].([]any)
	for _, raw := range tools {
		tool, _ := raw.(map[string]any)
		function, _ := tool["function"].(map[string]any)
		if function["name"] == wanted {
			return function
		}
	}
	return nil
}
