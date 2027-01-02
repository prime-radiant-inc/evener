package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/internal/e2ecap"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
	daemonserver "primeradiant.com/evener/server"
	"primeradiant.com/evener/test/e2e/fakellm"
)

// Only the model is scripted. The SSH host, two hubs, daemons, human RPC,
// Manager binding, observation lease, input, sandbox and histories are real.
func TestE2E_ManagerAcceptance(t *testing.T) {
	if os.Getenv("EVENER_SSH_E2E") != "1" || os.Getenv("EVENER_SSH_E2E_DEPLOY") != "1" {
		t.Skip("requires EVENER_SSH_E2E=1 EVENER_SSH_E2E_DEPLOY=1, writes only to a test-owned localhost SSH directory")
	}
	e2ecap.RequireLoopbackBind(t)
	e2ecap.RequireProcessInspect(t)
	if testing.Short() {
		t.Skip("live-stack e2e: SSH host, two hubs and daemons")
	}
	probe, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	if err := exec.CommandContext(probe, "ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=3", "localhost", "true").Run(); err != nil {
		t.Fatalf("required remote host unavailable: %v", err)
	}
	provider, err := fakellm.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(provider.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	local, human, _, hostDir, addr, remoteHost := startManagerAcceptanceSSHFixture(ctx, t, provider)
	if _, err := clientRequest[appwire.LaunchConfigResolved](ctx, human, appwire.MethodEvenerLaunchSetLayer, appwire.LaunchConfigSetLayerParams{CWD: local.workDir, Layer: "global", Config: appwire.LaunchConfigLayer{Sandbox: "restricted"}}); err != nil {
		t.Fatal(err)
	}
	const opening = "ACCEPT-MANAGER-OPENING"
	managerRef := startManagerThreadWithSandbox(ctx, t, human, local, opening, "restricted")
	next := func(marker string) *fakellm.Call {
		t.Helper()
		c, e := provider.Next(ctx.Done())
		if e != nil || !c.Contains(marker) {
			t.Fatalf("expected provider request for %q: call=%v err=%v", marker, c, e)
		}
		return c
	}
	outcome := func(c *fakellm.Call) appwire.SessionOperationResponse {
		t.Helper()
		var result appwire.SessionOperationResponse
		if !managerToolResult(c, &result) {
			t.Fatalf("Manager operation: %s, messages=%v", managerToolRefusal(c), c.Texts())
		}
		if result.Actor.Kind != "manager" || result.Actor.ManagerRef != managerRef {
			t.Fatalf("wrong Manager actor: %+v", result.Actor)
		}
		return result
	}
	call := next(opening)
	call.RespondToolCall("job_list", map[string]any{"hub": map[string]any{"mode": "discovery"}})
	call = next(opening)
	discovered := outcome(call)
	if discovered.Discover == nil {
		t.Fatalf("missing discovery: %+v", discovered)
	}
	hasEmptyRemote := false
	for _, source := range discovered.Discover.Sources {
		if source.ID == remoteHost {
			hasEmptyRemote = true
		}
	}
	for _, thread := range discovered.Discover.Threads.Data {
		if strings.HasPrefix(thread.Evener.Ref, remoteHost+":") {
			t.Fatalf("host was not empty at discovery: %+v", thread.Evener)
		}
	}
	if !hasEmptyRemote {
		t.Fatalf("empty remote host absent from source discovery: %+v", discovered.Discover.Sources)
	}
	call.RespondToolCall("model_list", map[string]any{"hub": map[string]any{"host": remoteHost, "refresh": true}})
	call = next(opening)
	models := outcome(call)
	selectedModel := ""
	if models.Models != nil {
		for _, model := range models.Models.Data {
			if model.Provider == "fake" && model.Model == fakellm.ModelID {
				selectedModel = model.Provider + "/" + model.Model
			}
		}
	}
	if selectedModel == "" {
		t.Fatalf("remote model unavailable: %+v", models.Models)
	}
	// Exercise live approval locally. The remote workflow below separately
	// exercises question and completion watches, not remote sandbox approval.
	const task = "ACCEPT-WORKER-TASK"
	call.RespondToolCall("delegate", map[string]any{"prompt": task, "hub": map[string]any{"cwd": local.workDir, "model": local.model, "watch": map[string]any{"events": []string{"question", "approval"}, "completion": true}}})
	var workerFirst *fakellm.Call
	var workerRef, workerInstance, watchID string
	for workerFirst == nil || workerRef == "" {
		call, e := provider.Next(ctx.Done())
		if e != nil {
			t.Fatal(e)
		}
		if call.Contains(task) {
			workerFirst = call
			continue
		}
		if !call.Contains(opening) {
			t.Fatalf("unexpected provider request: %v", call.Texts())
		}
		var created struct {
			Created struct{ Status, Ref, InstanceID string } `json:"created"`
			Watch   struct {
				Status  string `json:"status"`
				WatchID string `json:"watch_id"`
			} `json:"watch"`
			Input struct {
				Status string `json:"status"`
			} `json:"input"`
		}
		if !managerToolResult(call, &created) || created.Created.Status != "created" || created.Created.Ref == "" || created.Created.InstanceID == "" || created.Watch.Status != "attached" || created.Watch.WatchID == "" || created.Input.Status != "submitted" {
			t.Fatalf("create/watch/input: %+v messages=%v", created, call.Texts())
		}
		workerRef, workerInstance, watchID = created.Created.Ref, created.Created.InstanceID, created.Watch.WatchID
		call.RespondToolCall("communicate", communicateArgs("worker started"))
	}
	t.Cleanup(func() {
		stop, done := context.WithTimeout(context.Background(), 20*time.Second)
		defer done()
		if _, err := clientRequest[appwire.EmptyResponse](stop, human, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: workerRef}); err != nil {
			t.Errorf("worker shutdown: %v", err)
		}
	})
	var worker appwire.Thread
	awaitThread(ctx, t, human, workerRef, "independent restricted worker", func(thread appwire.Thread) bool {
		worker = thread
		return thread.Evener.InstanceID == workerInstance && thread.Evener.Access != nil
	})
	if worker.Evener.Manager || worker.Evener.ParentRef != "" || worker.Evener.Access.Sandbox != "restricted" || !worker.Evener.Capabilities.Queue || !worker.Evener.Capabilities.Steer {
		t.Fatalf("independent worker capabilities: %+v", worker.Evener)
	}
	const question = "ACCEPT-WORKER-QUESTION"
	workerFirst.RespondToolCall("ask_user", map[string]any{"questions": []any{map[string]any{"question": question, "options": []any{map[string]any{"label": "Proceed", "description": "Continue"}, map[string]any{"label": "Wait", "description": "Pause"}}}}})
	awaitThread(ctx, t, human, workerRef, "question pending", func(thread appwire.Thread) bool {
		return thread.Evener.AskPending && thread.Evener.PendingQuestion != nil && thread.Evener.PendingQuestion.Question == question
	})
	call = next(opening)
	if !call.Contains(watchID) {
		t.Fatal("Manager missed question watch")
	}
	call.RespondToolCall("job_status", map[string]any{"hub": map[string]any{"ref": workerRef}})
	call = next(opening)
	pending := outcome(call)
	if pending.Read == nil || !pending.Read.Thread.Evener.AskPending || pending.Read.Thread.Evener.PendingQuestion == nil || pending.Read.Thread.Evener.PendingQuestion.Question != question {
		t.Fatalf("Manager question status: %+v", pending.Read)
	}
	const answer = "ACCEPT-WORKER-ANSWER"
	call.RespondToolCall("delegate_send", map[string]any{"to": workerRef, "input_mode": "start", "content": answer, "client_mutation_id": newMutationID(t), "expected_instance_id": workerInstance})
	var afterAnswer *fakellm.Call
	for afterAnswer == nil {
		call, e := provider.Next(ctx.Done())
		if e != nil {
			t.Fatal(e)
		}
		if call.Contains(task) && call.Contains(answer) {
			afterAnswer = call
		} else if call.Contains(opening) {
			call.RespondToolCall("communicate", communicateArgs("answer sent"))
		} else {
			t.Fatalf("unexpected answer provider request: %v", call.Texts())
		}
	}
	outside := filepath.Join(t.TempDir(), "approval-target.txt")
	if err := os.WriteFile(outside, []byte("before approval\n"), 0600); err != nil {
		t.Fatal(err)
	}
	const approved = "ACCEPT-APPROVED-WRITE\n"
	afterAnswer.RespondToolCall("write_file", map[string]any{"file_path": outside, "content": approved})
	call = next(opening)
	if !call.Contains(watchID) {
		t.Fatal("Manager missed no-browser approval watch")
	}
	call.RespondToolCall("job_status", map[string]any{"hub": map[string]any{"ref": workerRef}})
	call = next(opening)
	approval := outcome(call)
	if approval.Read == nil || len(approval.Read.Thread.Evener.PendingEscalations) != 1 {
		t.Fatalf("pending approval status: %+v", approval.Read)
	}
	escalation := approval.Read.Thread.Evener.PendingEscalations[0]
	if escalation.DeniedPath != outside || escalation.Tool != "write_file" || escalation.EscalationID == "" {
		t.Fatalf("wrong approval: %+v", escalation)
	}
	if data, err := os.ReadFile(outside); err != nil || string(data) != "before approval\n" {
		t.Fatalf("write before approval: %q %v", data, err)
	}
	call.RespondToolCall("session_control", map[string]any{"action": "approval", "arguments": map[string]any{"ref": workerRef, "escalationId": escalation.EscalationID, "approve": true}})
	var afterApproval *fakellm.Call
	approvedByManager := false
	for afterApproval == nil || !approvedByManager {
		call, e := provider.Next(ctx.Done())
		if e != nil {
			t.Fatal(e)
		}
		if call.Contains(task) {
			afterApproval = call
			continue
		}
		if !call.Contains(opening) {
			t.Fatalf("unexpected approval provider request: %v", call.Texts())
		}
		control := outcome(call)
		if control.Control == nil || control.Control.Actor.ManagerRef != managerRef {
			t.Fatalf("approval actor: %+v", control.Control)
		}
		approvedByManager = true
		call.RespondToolCall("communicate", communicateArgs("approval granted"))
	}
	if data, err := os.ReadFile(outside); err != nil || string(data) != approved {
		t.Fatalf("approved write: %q %v", data, err)
	}
	const result = "ACCEPT-WORKER-RESULT"
	afterApproval.RespondToolCall("communicate", communicateArgs(result))
	for {
		call = next(opening)
		if !call.Contains(watchID) {
			t.Fatalf("completion notice missing watch: %v", call.Texts())
		}
		watches, err := clientRequest[appwire.SessionWatchesResponse](ctx, human, appwire.MethodEvenerThreadWatchesList, appwire.SessionActivityListParams{Ref: managerRef})
		if err != nil {
			t.Fatal(err)
		}
		finished := acceptanceWatchCompleted(watches, watchID)
		call.RespondToolCall("communicate", communicateArgs("worker observed"))
		if finished {
			break
		}
	}
	awaitThread(ctx, t, human, managerRef, "Manager idle", func(thread appwire.Thread) bool { return thread.Status.Type == appwire.ThreadStatusIdle })
	// Read history through the Manager, then compare it with both owners' saved
	// histories. This checks actor attribution and accepted completion, not prose.
	if _, err := clientRequest[appwire.TurnStartResponse](ctx, human, appwire.MethodTurnStart, appwire.TurnStartParams{Ref: managerRef, ExpectedInstanceID: localInstanceIDForTestRef(managerRef), ClientMutationID: newMutationID(t), Input: []appwire.InputItem{{Type: "text", Text: "ACCEPT-HISTORY-READ"}}}); err != nil {
		t.Fatal(err)
	}
	call = next("ACCEPT-HISTORY-READ")
	call.RespondToolCall("read_transcript", map[string]any{"hub": map[string]any{"ref": workerRef}})
	call = next("ACCEPT-HISTORY-READ")
	history := outcome(call)
	if history.Turns == nil || !workerTerminalAccepted(history.Turns.Data, result) {
		t.Fatalf("Manager transcript read missing: %+v", history)
	}
	call.RespondToolCall("communicate", communicateArgs("history read"))
	workerTurns, err := readTranscriptTurns(ctx, human, workerRef, "")
	if err != nil {
		t.Fatal(err)
	}
	managerTurns, err := readTranscriptTurns(ctx, human, managerRef, "")
	if err != nil {
		t.Fatal(err)
	}
	answered, decisions := false, 0
	for _, turn := range workerTurns {
		for _, item := range turn.Items {
			if item.Text == answer && item.Actor != nil && item.Actor.Kind == "manager" && item.Actor.ManagerRef == managerRef {
				answered = true
			}
			if item.EventKind == appwire.ThreadItemEventKindApprovalDecision {
				decisions++
				if item.Actor == nil || item.Actor.Kind != "manager" || item.Actor.ManagerRef != managerRef {
					t.Fatalf("wrong approval history actor: %+v", item.Actor)
				}
			}
		}
	}
	if !answered || decisions != 1 || !workerTerminalAccepted(workerTurns, result) || managerWatchNotices(managerTurns, watchID) < 2 {
		t.Fatalf("saved workflow: answer=%v approvals=%d completed=%v watch=%d worker=%v manager=%v", answered, decisions, workerTerminalAccepted(workerTurns, result), managerWatchNotices(managerTurns, watchID), managerItemSummary(workerTurns), managerItemSummary(managerTurns))
	}
	for _, name := range []string{"ask_user", "write_file"} {
		if !acceptanceHasTool(workerTurns, name) {
			t.Fatalf("worker history lacks actual %s call: %v", name, managerItemSummary(workerTurns))
		}
	}
	for _, name := range []string{"job_list", "model_list", "delegate", "job_status", "delegate_send", "session_control", "read_transcript"} {
		if !acceptanceHasTool(managerTurns, name) {
			t.Fatalf("Manager history lacks actual %s call: %v", name, managerItemSummary(managerTurns))
		}
	}
	// Add a second local Manager and a remote Manager as readable Manager targets.
	other, err := clientRequest[appwire.ThreadStartResponse](ctx, human, appwire.MethodThreadStart, appwire.ThreadStartParams{Harness: "evener", CWD: local.workDir, Model: local.model, Manager: true})
	if err != nil {
		t.Fatal(err)
	}
	otherRef := other.Thread.Evener.Ref
	t.Cleanup(func() {
		stop, done := context.WithTimeout(context.Background(), 20*time.Second)
		defer done()
		_, _ = clientRequest[appwire.EmptyResponse](stop, human, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: otherRef})
	})
	token, err := os.ReadFile(hostDir + "/state/auth-token")
	if err != nil {
		t.Fatal(err)
	}
	remote := hubStack{addr: addr, token: strings.TrimSpace(string(token)), workDir: hostDir + "/workspace", model: selectedModel}
	remoteHuman := remote.dialRPC(ctx, t)
	remoteStarted, err := clientRequest[appwire.ThreadStartResponse](ctx, remoteHuman, appwire.MethodThreadStart, appwire.ThreadStartParams{Harness: "evener", CWD: remote.workDir, Model: selectedModel, Manager: true})
	if err != nil {
		t.Fatal(err)
	}
	remoteLocalRef := remoteStarted.Thread.Evener.Ref
	t.Cleanup(func() {
		stop, done := context.WithTimeout(context.Background(), 20*time.Second)
		defer done()
		_, _ = clientRequest[appwire.EmptyResponse](stop, remoteHuman, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: remoteLocalRef})
	})
	remoteID, err := appwire.ParseRef(remoteLocalRef)
	if err != nil {
		t.Fatal(err)
	}
	remoteRef := (appwire.Ref{SourceID: remoteHost, ThreadID: remoteID.ThreadID}).String()
	for _, target := range []string{otherRef, remoteRef} {
		read, err := clientRequest[appwire.ThreadReadResponse](ctx, human, appwire.MethodThreadRead, appwire.ThreadReadParams{Ref: target})
		if err != nil {
			t.Fatalf("read Manager target %s: %v", target, err)
		}
		caps := read.Thread.Evener.Capabilities
		// The Manager bit is the session's own start-time property as its daemon
		// reports it.
		if !read.Thread.Evener.Manager || !caps.Queue || !caps.Steer || !caps.SkillInput || !caps.CommandInput || target == remoteRef && (caps.Clear || caps.Interrupt || caps.ChangeModel) {
			t.Fatalf("Manager target %s: %+v %v", target, read.Thread.Evener, err)
		}
	}
	awaitThread(ctx, t, human, managerRef, "Manager idle after history read", func(thread appwire.Thread) bool { return thread.Status.Type == appwire.ThreadStatusIdle })
	if _, err := clientRequest[appwire.TurnStartResponse](ctx, human, appwire.MethodTurnStart, appwire.TurnStartParams{Ref: managerRef, ExpectedInstanceID: localInstanceIDForTestRef(managerRef), ClientMutationID: newMutationID(t), Input: []appwire.InputItem{{Type: "text", Text: "ACCEPT-MANAGER-TARGETS"}}}); err != nil {
		t.Fatal(err)
	}
	for i, target := range []string{otherRef, remoteRef} {
		call = next("ACCEPT-MANAGER-TARGETS")
		if i == 0 {
			call.RespondToolCall("job_status", map[string]any{"hub": map[string]any{"ref": target}})
		} else {
			read := outcome(call)
			if read.Read == nil || read.Read.Thread.Evener.Ref != otherRef || !read.Read.Thread.Evener.Manager {
				t.Fatalf("local Manager target: %+v", read.Read)
			}
			call.RespondToolCall("job_status", map[string]any{"hub": map[string]any{"ref": target}})
		}
	}
	call = next("ACCEPT-MANAGER-TARGETS")
	remoteTarget := outcome(call)
	if remoteTarget.Read == nil || remoteTarget.Read.Thread.Evener.Ref != remoteRef || !remoteTarget.Read.Thread.Evener.Manager {
		t.Fatalf("remote Manager target: %+v", remoteTarget.Read)
	}
	call.RespondToolCall("communicate", communicateArgs("targets read"))
	// The remote Manager operates through its own hub under the start-flag
	// model: it reaches the sessions that hub reaches, starting with itself.
	// No cross-hub enable or peer binding participates.
	if _, err := clientRequest[appwire.TurnStartResponse](ctx, remoteHuman, appwire.MethodTurnStart, appwire.TurnStartParams{Ref: remoteLocalRef, ExpectedInstanceID: remoteStarted.Thread.Evener.InstanceID, ClientMutationID: newMutationID(t), Input: []appwire.InputItem{{Type: "text", Text: "ACCEPT-REMOTE-MANAGER"}}}); err != nil {
		t.Fatal(err)
	}
	call = next("ACCEPT-REMOTE-MANAGER")
	call.RespondToolCall("job_status", map[string]any{"hub": map[string]any{"ref": remoteLocalRef}})
	call = next("ACCEPT-REMOTE-MANAGER")
	var remoteRead appwire.SessionOperationResponse
	if !managerToolResult(call, &remoteRead) || remoteRead.Actor.Kind != "manager" || remoteRead.Actor.ManagerRef != remoteLocalRef || remoteRead.Read == nil || remoteRead.Read.Thread.Evener.Ref != remoteLocalRef || !remoteRead.Read.Thread.Evener.Manager {
		t.Fatalf("remote Manager read through its own hub: %+v refusal=%s", remoteRead, managerToolRefusal(call))
	}
	call.RespondToolCall("communicate", communicateArgs("remote Manager read"))
	acceptanceRemoteManagerInput(ctx, t, provider, local, remote, human, remoteHuman, managerRef, remoteHost, "")
	awaitThread(ctx, t, human, managerRef, "Manager idle", func(thread appwire.Thread) bool { return thread.Status.Type == appwire.ThreadStatusIdle })
	const ordinary = "ACCEPT-ORDINARY-TOOL"
	if _, err := clientRequest[appwire.TurnStartResponse](ctx, human, appwire.MethodTurnStart, appwire.TurnStartParams{Ref: managerRef, ExpectedInstanceID: localInstanceIDForTestRef(managerRef), ClientMutationID: newMutationID(t), Input: []appwire.InputItem{{Type: "text", Text: ordinary}}}); err != nil {
		t.Fatal(err)
	}
	call = next(ordinary)
	call.RespondToolCall("read_file", map[string]any{"file_path": local.readableFile})
	call = next(ordinary)
	// This must be an ordinary local tool result, not a stale Manager binding.
	if !call.Contains("notes for the fake tool round") {
		t.Fatalf("ordinary read_file returned no fixture bytes: %v", call.Texts())
	}
	var last map[string]any
	if managerToolResult(call, &last) {
		if _, ok := last["actor"]; ok {
			t.Fatalf("ordinary request used Manager operation: %v", last)
		}
	}
	call.RespondToolCall("communicate", communicateArgs("ordinary request succeeded"))
	awaitThread(ctx, t, human, managerRef, "ordinary request complete", func(thread appwire.Thread) bool { return thread.Status.Type == appwire.ThreadStatusIdle })
	final, err := readTranscriptTurns(ctx, human, managerRef, "")
	if err != nil {
		t.Fatal(err)
	}
	ordinarySucceeded := false
	for _, turn := range final {
		for _, item := range turn.Items {
			if item.Text == ordinary && item.Actor != nil && item.Actor.Kind == "human" {
				ordinarySucceeded = true
			}
		}
	}
	if !ordinarySucceeded {
		t.Fatalf("ordinary request not saved: %v", managerItemSummary(final))
	}
	// Manager and ordinary tools share the session. Using an ordinary tool
	// preserves the Manager's role and leaves its worker ordinary.
	if read, err := clientRequest[appwire.ThreadReadResponse](ctx, human, appwire.MethodThreadRead, appwire.ThreadReadParams{Ref: managerRef}); err != nil || !read.Thread.Evener.Manager {
		t.Fatalf("Manager role lost after ordinary tool use: %+v %v", read.Thread.Evener, err)
	}
	if read, err := clientRequest[appwire.ThreadReadResponse](ctx, human, appwire.MethodThreadRead, appwire.ThreadReadParams{Ref: workerRef}); err != nil || !read.Thread.Evener.Capabilities.Send || read.Thread.Evener.Manager {
		t.Fatalf("worker state after ordinary round: %+v %v", read.Thread.Evener, err)
	}
	// Remote model and selected Manager statuses were checked before creation;
	// persisted remote Manager input confirms its turn ran on the remote daemon.
	remoteTurns, err := readTranscriptTurns(ctx, remoteHuman, remoteLocalRef, "")
	if err != nil {
		t.Fatal(err)
	}
	foundRemote := false
	for _, turn := range remoteTurns {
		for _, item := range turn.Items {
			if item.Text == "ACCEPT-REMOTE-MANAGER" {
				foundRemote = true
			}
		}
	}
	if !foundRemote {
		t.Fatalf("remote Manager history missing: %v", managerItemSummary(remoteTurns))
	}
	if !acceptanceHasTool(remoteTurns, "job_status") || !acceptanceHasTool(final, "read_file") {
		t.Fatalf("actual remote status or ordinary file call absent: remote=%v local=%v", managerItemSummary(remoteTurns), managerItemSummary(final))
	}
}

func acceptanceRemoteManagerInput(ctx context.Context, t *testing.T, provider *fakellm.Server, local, remote hubStack, human, remoteHuman *appwire.Client, managerRef, remoteHost, managerHubID string) {
	t.Helper()
	worker, err := clientRequest[appwire.ThreadStartResponse](ctx, remoteHuman, appwire.MethodThreadStart, appwire.ThreadStartParams{Harness: "evener", CWD: remote.workDir, Model: remote.model})
	if err != nil {
		t.Fatal(err)
	}
	workerRef, instance := worker.Thread.Evener.Ref, worker.Thread.Evener.InstanceID
	t.Cleanup(func() {
		stop, done := context.WithTimeout(context.Background(), 20*time.Second)
		defer done()
		if _, err := clientRequest[appwire.EmptyResponse](stop, remoteHuman, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: workerRef}); err != nil {
			t.Errorf("remote worker shutdown: %v", err)
		}
	})
	parsed, err := appwire.ParseRef(workerRef)
	if err != nil {
		t.Fatal(err)
	}
	target := workerRef
	if remoteHost != "" {
		target = (appwire.Ref{SourceID: remoteHost, ThreadID: parsed.ThreadID}).String()
	}
	const opening, task, question, answer = "ACCEPT-REMOTE-SEND", "ACCEPT-REMOTE-TASK", "ACCEPT-REMOTE-QUESTION", "ACCEPT-REMOTE-ANSWER"
	awaitThread(ctx, t, human, managerRef, "Manager ready for remote input", func(thread appwire.Thread) bool { return thread.Status.Type == appwire.ThreadStatusIdle })
	if _, err := clientRequest[appwire.TurnStartResponse](ctx, human, appwire.MethodTurnStart, appwire.TurnStartParams{Ref: managerRef, ExpectedInstanceID: localInstanceIDForTestRef(managerRef), ClientMutationID: newMutationID(t), Input: []appwire.InputItem{{Type: "text", Text: opening}}}); err != nil {
		t.Fatal(err)
	}
	managerCall, err := provider.Next(ctx.Done())
	if err != nil || !managerCall.Contains(opening) {
		t.Fatalf("remote input driver: call=%v err=%v", managerCall, err)
	}
	// Keep the same human subscription through Manager attach, clear and
	// reattach. A later terminal notification must reach this original client.
	observer := local.dialRPC(ctx, t)
	if _, err := observer.ThreadRead(ctx, appwire.ThreadReadParams{Ref: target, Subscribe: true}); err != nil {
		t.Fatal(err)
	}
	attach := func(call *fakellm.Call) (*fakellm.Call, string) {
		t.Helper()
		call.RespondToolCall("job_watch", map[string]any{"operation": "create", "hub": map[string]any{"ref": target, "events": []string{"question"}, "completion": true}})
		next, err := provider.Next(ctx.Done())
		if err != nil || !next.Contains(opening) {
			t.Fatalf("remote watch attach provider: %v", err)
		}
		watches, err := clientRequest[appwire.SessionWatchesResponse](ctx, human, appwire.MethodEvenerThreadWatchesList, appwire.SessionActivityListParams{Ref: managerRef})
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range watches.Watches {
			if row.Watch.Active && row.Watch.Target == target && next.Contains(row.Watch.ID) {
				return next, row.Watch.ID
			}
		}
		t.Fatalf("remote watch absent from durable activity: %+v", watches.Watches)
		return nil, ""
	}
	managerCall, clearedWatch := attach(managerCall)
	managerCall.RespondToolCall("job_watch", map[string]any{"operation": "clear", "watch_id": clearedWatch})
	managerCall, err = provider.Next(ctx.Done())
	if err != nil || !managerCall.Contains(opening) {
		t.Fatalf("remote watch clear: call=%v err=%v", managerCall, err)
	}
	managerCall, watchID := attach(managerCall)
	if watchID == clearedWatch {
		t.Fatal("cleared remote watch remained active")
	}
	var queueMutations, inputMutations []string
	var managerDirectInputs []acceptanceManagerInputMutation
	for _, message := range []string{task, answer} {
		mutationID := newMutationID(t)
		inputMutations = append(inputMutations, mutationID)
		arguments := map[string]any{"to": target, "input_mode": "start", "content": message, "client_mutation_id": mutationID, "expected_instance_id": instance}
		managerCall.RespondToolCall("delegate_send", arguments)
		var targetCall *fakellm.Call
		managerCall = nil
		for targetCall == nil || managerCall == nil {
			call, err := provider.Next(ctx.Done())
			if err != nil {
				t.Fatal(err)
			}
			if call.Contains(opening) {
				var result appwire.SessionOperationResponse
				if !managerToolResult(call, &result) || result.Start == nil || result.Actor.Kind != "manager" || result.Actor.ManagerRef != managerRef {
					var payload map[string]any
					managerToolResult(call, &payload)
					t.Fatalf("Manager-to-remote input: result=%+v payload=%v refusal=%s", result, payload, managerToolRefusal(call))
				}
				managerCall = call
			} else if call.Contains(message) {
				targetCall = call
			} else {
				t.Fatalf("unexpected remote input provider request: %v", call.Texts())
			}
		}
		if message == task {
			firstResult := appwire.SessionOperationResponse{}
			if !managerToolResult(managerCall, &firstResult) || firstResult.Start == nil || firstResult.Start.Receipt.Disposition != appwire.MutationDispositionApplied || firstResult.Start.Receipt.ClientMutationID != mutationID {
				t.Fatalf("initial Manager input receipt: %+v", firstResult)
			}
			// Replay the exact accepted request while the provider still holds the
			// worker. The typed receipt contract, not a success string, identifies replay.
			managerCall.RespondToolCall("delegate_send", arguments)
			managerCall, err = provider.Next(ctx.Done())
			if err != nil || !managerCall.Contains(opening) {
				t.Fatalf("Manager exact replay result: call=%v err=%v", managerCall, err)
			}
			var replay appwire.SessionOperationResponse
			if !managerToolResult(managerCall, &replay) || replay.Start == nil || replay.Start.Receipt.Disposition != appwire.MutationDispositionReplayed || replay.Start.Receipt.ClientMutationID != mutationID || replay.Start.Receipt.TurnID != firstResult.Start.Receipt.TurnID {
				t.Fatalf("Manager exact replay receipt: first=%+v replay=%+v", firstResult.Start.Receipt, replay)
			}
			targetCall.RespondToolCall("ask_user", map[string]any{"questions": []any{map[string]any{"question": question, "options": []any{map[string]any{"label": "Proceed", "description": "Continue"}, map[string]any{"label": "Wait", "description": "Pause"}}}}})
			awaitThread(ctx, t, human, target, "remote question pending", func(thread appwire.Thread) bool {
				return thread.Evener.AskPending && thread.Evener.PendingQuestion != nil && thread.Evener.PendingQuestion.Question == question
			})
			// End the Manager turn so the question must wake it through its
			// durable remote watch, not a polling loop or browser answer.
			managerCall.RespondToolCall("communicate", communicateArgs("waiting for remote question"))
			managerCall, err = provider.Next(ctx.Done())
			if err != nil || !managerCall.Contains(opening) || !managerCall.Contains(watchID) {
				t.Fatalf("remote question watch wake: call=%v err=%v", managerCall, err)
			}
		} else {
			managerCall, targetCall, queueMutations, managerDirectInputs = acceptanceRemoteQueueControls(ctx, t, provider, remoteHuman, managerCall, targetCall, workerRef, target, instance, opening, task, managerRef)
			targetCall.RespondToolCall("communicate", communicateArgs("remote answer received"))
		}
	}
	managerCall.RespondToolCall("communicate", communicateArgs("remote work answered"))
	awaitThread(ctx, t, remoteHuman, workerRef, "remote worker settled", func(thread appwire.Thread) bool { return thread.Status.Type == appwire.ThreadStatusIdle })
	for {
		call, err := provider.Next(ctx.Done())
		if err != nil || !call.Contains(opening) || !call.Contains(watchID) {
			t.Fatalf("remote completion watch wake: call=%v err=%v", call, err)
		}
		watches, err := clientRequest[appwire.SessionWatchesResponse](ctx, human, appwire.MethodEvenerThreadWatchesList, appwire.SessionActivityListParams{Ref: managerRef})
		if err != nil {
			t.Fatal(err)
		}
		call.RespondToolCall("communicate", communicateArgs("remote completion observed"))
		if acceptanceWatchCompleted(watches, watchID) {
			break
		}
	}
	humanTerminal := false
	for !humanTerminal {
		select {
		case notice, open := <-observer.Notifications():
			if !open {
				t.Fatal("human subscription closed after Manager watch")
			}
			if notice.Method == appwire.NotifyHistoryUpdated {
				var history appwire.HistoryUpdatedParams
				if json.Unmarshal(notice.Params, &history) != nil {
					t.Fatal("invalid human history update")
				}
				for _, item := range history.Items {
					if item.Text == "remote answer received" && item.Observation != nil && item.Observation.EndTurn && item.Observation.EndReason == "done" && item.Observation.CausalKnown && item.Observation.TerminalAccepted != nil && *item.Observation.TerminalAccepted {
						humanTerminal = true
					}
				}
			}
		case <-ctx.Done():
			t.Fatal("original human missed remote terminal after Manager attach/clear")
		}
	}
	turns, err := readTranscriptTurns(ctx, remoteHuman, workerRef, "")
	if err != nil {
		t.Fatal(err)
	}
	if !workerTerminalAccepted(turns, "remote answer received") {
		t.Fatal("remote saved history lost accepted completion")
	}
	if managerHubID == "" {
		managerHubID, err = hubcore.NewHubIdentityStore(filepath.Join(local.home, "state", "evener", "index.db")).HubID()
		if err != nil {
			t.Fatal(err)
		}
	}
	caller, err := appwire.ParseRef(managerRef)
	if err != nil {
		t.Fatal(err)
	}
	wantActor := (appwire.Ref{SourceID: managerHubID, ThreadID: caller.ThreadID}).String()
	if remoteHost == "" {
		wantActor = managerRef
	}
	stateHome := filepath.Join(remote.home, "state")
	if remote.home == "" {
		stateHome = filepath.Join(filepath.Dir(remote.workDir), "home", "state")
	}
	stateDir, err := resolveEvenerStateDirWithStateHome(remote.workDir, "", stateHome)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(stateDir, "mutations", instance+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var saved struct {
		Journal map[string]struct {
			Actor               schema.SessionActor `json:"actor"`
			Method              string              `json:"method"`
			StableTurnID        string              `json:"stable_turn_id"`
			StableQueueEntryIDs []string            `json:"stable_queue_entry_ids"`
		} `json:"journal"`
	}
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	for _, id := range queueMutations {
		if record, ok := saved.Journal[id]; !ok || record.Actor.Kind != "manager" || record.Actor.ManagerRef != wantActor {
			t.Errorf("remote queue mutation %s saved actor=%+v exists=%t, want %s", id, record.Actor, ok, wantActor)
		}
	}
	for _, direct := range managerDirectInputs {
		record, ok := saved.Journal[direct.MutationID]
		if !ok || record.Actor.Kind != "manager" || record.Actor.ManagerRef != wantActor || record.Method != "turn/"+direct.Mode {
			t.Errorf("Manager %s mutation %s saved actor=%+v method=%q exists=%t, want Manager %s and method turn/%s", direct.Mode, direct.MutationID, record.Actor, record.Method, ok, wantActor, direct.Mode)
		}
		if direct.Mode == "queue" && (len(record.StableQueueEntryIDs) != 1 || record.StableQueueEntryIDs[0] != direct.QueueEntryID) {
			t.Errorf("Manager queue mutation %s saved queue entry IDs=%v, want receipt entry %q", direct.MutationID, record.StableQueueEntryIDs, direct.QueueEntryID)
		}
		count := 0
		for _, turn := range turns {
			for _, item := range turn.Items {
				if strings.Contains(item.Text, direct.Payload) {
					count++
					if item.Actor == nil || item.Actor.Kind != "manager" || item.Actor.ManagerRef != wantActor {
						t.Errorf("saved Manager %s payload %q actor=%+v, want Manager %s", direct.Mode, direct.Payload, item.Actor, wantActor)
					}
				}
			}
		}
		if count != 1 {
			t.Errorf("saved Manager %s payload %q count=%d, want exactly one", direct.Mode, direct.Payload, count)
		}
	}
	for i, id := range inputMutations {
		record, ok := saved.Journal[id]
		if !ok || record.Actor.Kind != "manager" || record.Actor.ManagerRef != wantActor || record.Method != "turn/start" || record.StableTurnID == "" {
			t.Errorf("saved input mutation %s actor=%+v method=%q stableTurnID=%q exists=%t", id, record.Actor, record.Method, record.StableTurnID, ok)
		}
		foundIdentity := 0
		for _, turn := range turns {
			for _, item := range turn.Items {
				if item.ClientMutationID == id && item.Text == []string{task, answer}[i] && item.TurnID == record.StableTurnID {
					foundIdentity++
				}
			}
		}
		if foundIdentity != 1 {
			t.Errorf("mutation %s saved input identity count=%d, want one (turn %q)", id, foundIdentity, record.StableTurnID)
		}
	}
	for _, message := range []string{task, answer} {
		found := false
		for _, turn := range turns {
			for _, item := range turn.Items {
				if strings.Contains(item.Text, message) {
					found = true
					if item.Actor == nil || item.Actor.Kind != "manager" || item.Actor.ManagerRef != wantActor {
						t.Fatalf("remote persisted actor=%+v, want Manager %s", item.Actor, wantActor)
					}
				}
			}
		}
		if !found {
			t.Fatalf("remote input absent from history: %q", message)
		}
	}
	for _, message := range []string{task, answer} {
		count := 0
		for _, turn := range turns {
			for _, item := range turn.Items {
				if item.Text == message {
					count++
				}
			}
		}
		if count != 1 {
			t.Fatalf("accepted Manager input %q saved %d times, want exactly once", message, count)
		}
	}
	for _, message := range []string{"ACCEPT-REMOTE-DRAIN-INPUT", "ACCEPT-REMOTE-PROMOTE"} {
		count := 0
		for _, turn := range turns {
			for _, item := range turn.Items {
				if strings.Contains(item.Text, message) {
					count++
					if item.Actor == nil || item.Actor.Kind != "manager" || item.Actor.ManagerRef != wantActor {
						t.Errorf("saved synthesized input %q actor=%+v, want Manager %s", message, item.Actor, wantActor)
					}
				}
			}
		}
		if count != 1 {
			t.Errorf("saved synthesized input %q count=%d, want one", message, count)
		}
	}
}

func acceptanceHasTool(turns []appwire.Turn, name string) bool {
	for _, turn := range turns {
		for _, item := range turn.Items {
			if item.ToolName == name && item.CallID != "" && item.Error == "" {
				return true
			}
		}
	}
	return false
}

func acceptanceWatchCompleted(watches appwire.SessionWatchesResponse, watchID string) bool {
	for _, row := range watches.Watches {
		if row.Watch.ID == watchID {
			return row.State == appwire.SessionWatchStateEnded && !row.Watch.Active && row.Watch.EndReason == "completed"
		}
	}
	return false
}

// startManagerAcceptanceSSHFixture owns the disposable A-to-B localhost SSH
// setup shared by the original acceptance and readiness tests. It creates no
// sessions; each caller owns those through the returned human client.
func startManagerAcceptanceSSHFixture(ctx context.Context, t *testing.T, provider *fakellm.Server) (hubStack, *appwire.Client, *hostSSH, string, string, string) {
	t.Helper()
	host := newHostSSH(t, "localhost", "")
	hostDir := filepath.Join(os.TempDir(), "evener-manager-accept-"+hostDeployRunID())
	host.prepareDeployDir(hostDir)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanupManagerAcceptanceFixture(t, host, addr, hostDir+"/"+hostDeployToml, hostDir+"/bin/evener-real", hostDir, hostListenerProofBudget, false)
	})
	host.writeFile(hostDir+"/"+hostDeployToml, hostDeployConfig(hostDir, addr))
	localBinary := filepath.Join(liveStackBinaries(t, repoRootForTestMain()), "evener")
	host.mustRun("cp " + shellquote.RemoteWord(localBinary) + " " + shellquote.RemoteWord(hostDir+"/bin/evener-real"))
	host.mustRun("mkdir -p " + shellquote.RemoteWord(hostDir+"/home/config/evener") + " " + shellquote.RemoteWord(hostDir+"/workspace"))
	host.writeFile(hostDir+"/home/config/evener/providers.toml", []byte(fmt.Sprintf("default = \"fake\"\n[providers.fake]\nbase = \"openai-compatible\"\nbase_url = %q\napi_key = \"fakellm-not-a-secret\"\n", provider.BaseURL())))
	host.writeFile(hostDir+"/bin/evener", []byte(fmt.Sprintf("#!/bin/sh\nexport HOME=%s XDG_CONFIG_HOME=%s XDG_STATE_HOME=%s XDG_CACHE_HOME=%s EVENER_PROVIDERS_CONFIG=%s\nexec %s \"$@\"\n", shellquote.RemoteWord(hostDir+"/home"), shellquote.RemoteWord(hostDir+"/home/config"), shellquote.RemoteWord(hostDir+"/home/state"), shellquote.RemoteWord(hostDir+"/home/cache"), shellquote.RemoteWord(hostDir+"/home/config/evener/providers.toml"), shellquote.RemoteWord(hostDir+"/bin/evener-real"))))
	host.mustRun("chmod 700 " + shellquote.RemoteWord(hostDir+"/bin/evener"))
	sshDir := hostDeploySSHWrapper(t, hostDir, hostDir+"/home/config/evener/providers.toml")
	t.Setenv("PATH", sshDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	local := startHubStack(t, provider)
	human := local.dialRPC(ctx, t)
	const remoteHost = "accept-remote"
	if _, err := hostAddCommittedRow(ctx, human, appwire.HostAddParams{Entry: appwire.HostEntry{Name: remoteHost, Address: "localhost", EvenerPath: hostDir + "/bin/evener-real", ConfigPath: hostDir + "/" + hostDeployToml, Addr: addr}}); err != nil {
		t.Fatal(err)
	}
	awaitHostAttachedWithin(ctx, t, human, remoteHost, hostDeployAttachTimeout)
	return local, human, host, hostDir, addr, remoteHost
}

// cleanupManagerAcceptanceFixture stops the fixture's host hub and reaps its
// daemons, within the given proof budget. alreadySignaled says the caller has
// already run the hub kill command and proved the listener closed; the cleanup
// then proves without signalling again.
func cleanupManagerAcceptanceFixture(t *testing.T, host *hostSSH, addr, configPath, binaryPath, hostDir string, proofBudget time.Duration, alreadySignaled bool) {
	t.Helper()
	var shutdownProved bool
	if alreadySignaled {
		shutdownProved = stopHostListenerAlreadySignaled(t, host, addr, configPath, binaryPath, proofBudget)
	} else {
		shutdownProved = stopHostListenerWithin(t, host, addr, configPath, binaryPath, proofBudget)
	}
	if err := host.tryRun(hostDaemonReapCommand(hostDir)); err != nil {
		t.Errorf("reap SSH-hosted daemons: %v", err)
		retainHostCleanupRoot(t)
		return
	}
	if shutdownProved {
		if err := host.tryRun("rm -rf " + shellquote.RemoteWord(hostDir)); err != nil {
			t.Errorf("clean SSH fixture: %v", err)
		}
	}
}

// Only external model responses are scripted. Manager schemas, runtime transport,
// hub paging, daemon admission, queue consumption and transcript ownership run live.
func TestE2E_ManagerPagesPendingCallsAndQueuesOneAnswer(t *testing.T) {
	e2ecap.RequireLoopbackBind(t)
	e2ecap.RequireProcessInspect(t)
	if testing.Short() {
		t.Skip("live-stack e2e: real hub and daemon processes")
	}
	provider := newFakeLLMProvider(t)
	batches := make(chan []map[string]any, 1)
	var batch []map[string]any
	for i := range appwire.MaxPendingAskComposites + 1 {
		batch = append(batch, voiceQuestionTool(fmt.Sprintf("manager-page-call-%d", i), "ask_user", map[string]any{
			"question": fmt.Sprintf("MANAGER_QUESTION_TOKEN_%d", i),
			"options":  []any{map[string]any{"label": "OPTION_TOKEN_A", "description": ""}, map[string]any{"label": "OPTION_TOKEN_B", "description": ""}},
		}))
	}
	batches <- batch
	baseURL := voiceQuestionBatchProvider(t, provider.BaseURL(), batches)
	stack := startHubStackOnProvider(t, fmt.Sprintf(`
default = "fake"
[providers.fake]
base = "openai-compatible"
base_url = %q
api_key = "fakellm-not-a-secret"
`, baseURL), "fake/"+fakellm.ModelID)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	human := stack.dialRPC(ctx, t)
	const workerOpening = "MANAGER_PAGE_WORKER_TOKEN"
	const managerOpening = "MANAGER_PAGE_OWNER_TOKEN"
	worker := startLiveThread(ctx, t, human, stack, workerOpening)
	awaitThread(ctx, t, human, worker, "pending multi-call set", func(thread appwire.Thread) bool {
		return thread.Evener.ActiveTurnID == "" && thread.Evener.PendingAsk != nil && thread.Evener.PendingAsk.CompositeTotal == len(batch)
	})
	manager := startManagerThread(ctx, t, human, stack, managerOpening)
	call, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatal(err)
	}
	if !call.Contains(managerOpening) {
		t.Fatal("fixture did not reach the Manager's model boundary")
	}
	call.RespondToolCall("job_status", map[string]any{"hub": map[string]any{"ref": worker}})
	call, err = provider.Next(ctx.Done())
	if err != nil {
		t.Fatal(err)
	}
	var status appwire.SessionOperationResponse
	if !managerToolResult(call, &status) || status.Read == nil {
		t.Fatalf("Manager status did not return the worker: %s", managerToolRefusal(call))
	}
	state := status.Read.Thread.Evener.PendingAsk
	if state == nil || state.BootGeneration == "" || !state.CallsTruncated || len(state.Calls) != appwire.MaxPendingAskComposites || state.CompositeTotal != len(batch) {
		t.Fatalf("Manager did not receive the bounded live set: %+v", state)
	}
	seen := make(map[appwire.PendingAskCall]bool)
	offset := 0
	for {
		call.RespondToolCall("job_status", map[string]any{"hub": map[string]any{
			"ref": worker, "expected_ask_revision": state.Revision, "expected_ask_boot_generation": state.BootGeneration, "offset": offset, "limit": 3,
		}})
		call, err = provider.Next(ctx.Done())
		if err != nil {
			t.Fatal(err)
		}
		var result appwire.SessionOperationResponse
		if !managerToolResult(call, &result) || result.Read == nil || result.Read.PendingAskPage == nil {
			t.Fatalf("Manager page did not survive the complete tool route: %s", managerToolRefusal(call))
		}
		page := result.Read.PendingAskPage
		if page.Total != len(batch) || page.CalllessCount != 0 || len(page.Composites) > 3 {
			t.Fatalf("invalid bounded pending-call page: %+v", page)
		}
		for _, composite := range page.Composites {
			if seen[composite] {
				t.Fatalf("duplicate pending composite: %+v", composite)
			}
			seen[composite] = true
		}
		if page.NextOffset == nil {
			break
		}
		if *page.NextOffset <= offset {
			t.Fatalf("page did not advance: %+v", page)
		}
		offset = *page.NextOffset
	}
	if len(seen) != len(batch) {
		t.Fatalf("paged %d composites, want %d", len(seen), len(batch))
	}
	const answer = "MANAGER_QUEUED_ANSWER_TOKEN"
	mutationID := newMutationID(t)
	call.RespondToolCall("delegate_send", map[string]any{
		"to": worker, "input_mode": "queue", "content": answer, "client_mutation_id": mutationID,
		"expected_instance_id":  status.Read.Thread.Evener.InstanceID,
		"expected_ask_revision": state.Revision, "expected_ask_boot_generation": state.BootGeneration,
	})
	var managerAfter, workerAfter *fakellm.Call
	for managerAfter == nil || workerAfter == nil {
		next, err := provider.Next(ctx.Done())
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case next.Contains(managerOpening):
			managerAfter = next
		case next.Contains(workerOpening) && next.Contains(answer):
			workerAfter = next
		default:
			t.Fatal("unexpected model request while consuming queued answer")
		}
	}
	var admitted appwire.SessionOperationResponse
	if !managerToolResult(managerAfter, &admitted) || admitted.Queue == nil || admitted.Queue.Receipt.ClientMutationID != mutationID || admitted.Queue.Receipt.Disposition != appwire.MutationDispositionApplied || admitted.Actor.ManagerRef != manager {
		t.Fatalf("Manager queue receipt lost admission or attribution: %+v", admitted)
	}
	var cleared appwire.Thread
	awaitThread(ctx, t, human, worker, "captured questions consumed", func(thread appwire.Thread) bool {
		cleared = thread
		return !thread.Evener.AskPending && thread.Evener.PendingQuestion == nil && thread.Evener.PendingAsk != nil && thread.Evener.PendingAsk.CompositeTotal == 0
	})
	if cleared.Evener.PendingAsk.Revision <= state.Revision {
		t.Fatal("queue consumption did not advance the pending-set revision")
	}
	workerAfter.RespondToolCall("communicate", communicateArgs("MANAGER_ANSWER_CONSUMED_TOKEN"))
	managerAfter.RespondToolCall("communicate", communicateArgs("MANAGER_QUEUE_VERIFIED_TOKEN"))
}

func TestManagerAcceptanceCompletionEvidence(t *testing.T) {
	t.Parallel()
	const watchID = "watch-acceptance"
	for _, note := range []string{"", "WATCH-NOTICE-ALTERNATE", "通知"} {
		t.Run(note, func(t *testing.T) {
			completed := appwire.SessionWatch{State: appwire.SessionWatchStateEnded, Watch: appwire.EvenerWatchInfo{ID: watchID, EndReason: "completed", Note: note}}
			for _, tc := range []struct {
				name  string
				watch appwire.SessionWatch
				want  bool
			}{
				{"completed", completed, true},
				{"armed", appwire.SessionWatch{State: appwire.SessionWatchStateArmed, Watch: appwire.EvenerWatchInfo{ID: watchID, Active: true}}, false},
				{"restart", appwire.SessionWatch{State: appwire.SessionWatchStateEnded, Watch: appwire.EvenerWatchInfo{ID: watchID, EndReason: "restart"}}, false},
				{"other-watch", appwire.SessionWatch{State: appwire.SessionWatchStateEnded, Watch: appwire.EvenerWatchInfo{ID: "watch-other", EndReason: "completed"}}, false},
				{"unknown", appwire.SessionWatch{State: appwire.SessionWatchStateUnknown, Watch: appwire.EvenerWatchInfo{ID: watchID, EndReason: "completed"}}, false},
				{"still-active", appwire.SessionWatch{State: appwire.SessionWatchStateEnded, Watch: appwire.EvenerWatchInfo{ID: watchID, EndReason: "completed", Active: true}}, false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					response := appwire.SessionWatchesResponse{Watches: []appwire.SessionWatch{tc.watch}}
					if got := acceptanceWatchCompleted(response, watchID); got != tc.want {
						t.Fatalf("completion=%t, want %t for %+v", got, tc.want, tc.watch)
					}
				})
			}
		})
	}
}

func TestManagerAcceptanceRequiresSSHOptIns(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, ssh, deploy string
	}{
		{name: "default"},
		{name: "read only", ssh: "1"},
		{name: "deploy only", deploy: "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			marker := filepath.Join(dir, "attempted")
			if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte("#!/bin/sh\n: > \"$(dirname \"$0\")/attempted\"\nexit 1\n"), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("EVENER_SSH_E2E", tc.ssh)
			t.Setenv("EVENER_SSH_E2E_DEPLOY", tc.deploy)
			output, runErr := exec.Command(executable, "-test.run=^TestE2E_ManagerAcceptance$", "-test.v").CombinedOutput()
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("SSH attempted without both opt-ins: marker error=%v", err)
			}
			if runErr != nil {
				t.Fatalf("default acceptance invocation failed: %v\n%s", runErr, output)
			}
		})
	}
}

// Script only the external model. The answer passes through the Manager's
// delegate_send, real input admission, transcript and shared observation owner.
func TestE2E_ManagerQuestionContinuation(t *testing.T) {
	e2ecap.RequireLoopbackBind(t)
	e2ecap.RequireProcessInspect(t)
	if testing.Short() {
		t.Skip("live-stack e2e: builds binaries and runs hub + daemons")
	}
	scenarios := []struct {
		name           string
		pending, twice bool
	}{
		{"progress_before_question", false, false},
		{"attach_pending_question", true, false},
		{"two_successive_questions", false, true},
	}
	cases := make([]concurrentCase, 0, len(scenarios))
	for _, scenario := range scenarios {
		cases = append(cases, concurrentCase{name: scenario.name, run: func(t *testing.T) {
			provider, err := fakellm.New()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(provider.Close)
			stack := startHubStack(t, provider)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			human := stack.dialRPC(ctx, t)
			worker := startLiveThread(ctx, t, human, stack, "CONTINUATION-WORKER")
			workerCall, err := provider.Next(ctx.Done())
			if err != nil {
				t.Fatal(err)
			}
			manager := startManagerThread(ctx, t, human, stack, "CONTINUATION-MANAGER")
			managerCall, err := provider.Next(ctx.Done())
			if err != nil {
				t.Fatal(err)
			}
			watchID := ""
			register := func() {
				managerCall.RespondToolCall("job_watch", map[string]any{"operation": "create", "hub": map[string]any{"ref": worker, "events": []string{"question", "communicate"}, "completion": true}})
				managerCall, err = provider.Next(ctx.Done())
				if err != nil {
					t.Fatal(err)
				}
				watches, err := clientRequest[appwire.SessionWatchesResponse](ctx, human, appwire.MethodEvenerThreadWatchesList, appwire.SessionActivityListParams{Ref: manager})
				if err != nil {
					t.Fatal(err)
				}
				for _, row := range watches.Watches {
					if row.State == appwire.SessionWatchStateArmed {
						watchID = row.Watch.ID
					}
				}
				if watchID == "" {
					t.Fatalf("no armed watch: %+v", watches)
				}
			}
			if !scenario.pending {
				register()
				managerCall.RespondToolCall("communicate", communicateArgs("await question"))
			}
			progress := communicateArgs("CONTINUATION-PROGRESS")
			progress["next"] = "send_and_continue"
			workerCall.RespondToolCall("communicate", progress)
			for {
				call, err := provider.Next(ctx.Done())
				if err != nil {
					t.Fatal(err)
				}
				if call.Contains("CONTINUATION-WORKER") {
					workerCall = call
					break
				}
				call.RespondToolCall("communicate", communicateArgs("progress observed"))
			}
			workerCall.RespondToolCall("ask_user", map[string]any{"questions": []any{map[string]any{"question": "CONTINUATION-QUESTION", "options": []any{map[string]any{"label": "Yes", "description": "continue"}, map[string]any{"label": "No", "description": "stop"}}}}})
			var questionTurn, instance string
			awaitThread(ctx, t, human, worker, "pending question", func(thread appwire.Thread) bool {
				instance = thread.Evener.InstanceID
				return questionSettled(thread)
			})
			if scenario.pending {
				register()
			} else {
				managerCall, err = provider.Next(ctx.Done())
				if err != nil {
					t.Fatal(err)
				}
			}
			managerCall.RespondToolCall("delegate_send", map[string]any{"to": worker, "input_mode": "start", "content": "CONTINUATION-ANSWER", "client_mutation_id": newMutationID(t), "expected_instance_id": instance})
			for {
				call, err := provider.Next(ctx.Done())
				if err != nil {
					t.Fatal(err)
				}
				if call.Contains("CONTINUATION-WORKER") && call.Contains("CONTINUATION-ANSWER") {
					workerCall = call
					break
				}
				call.RespondToolCall("communicate", communicateArgs("answer admitted"))
			}
			turns, err := readTranscriptTurns(ctx, human, worker, "")
			if err != nil {
				t.Fatal(err)
			}
			answerTurn := ""
			for _, turn := range turns {
				for _, item := range turn.Items {
					if item.ToolName == "ask_user" {
						questionTurn = turn.ID
					}
					if item.Text == "CONTINUATION-ANSWER" {
						if item.Actor == nil || item.Actor.ManagerRef != manager {
							t.Fatalf("answer actor: %+v", item.Actor)
						}
						answerTurn = turn.ID
						t.Logf("persisted answer: questionTurn=%s answerTurn=%s", questionTurn, answerTurn)
					}
				}
			}
			if questionTurn == "" || answerTurn == "" || answerTurn == questionTurn {
				t.Fatalf("execution transition absent: question=%s answer=%s", questionTurn, answerTurn)
			}
			if scenario.twice {
				workerCall.RespondToolCall("ask_user", map[string]any{"questions": []any{map[string]any{"question": "SECOND-QUESTION", "options": []any{map[string]any{"label": "Yes", "description": "continue"}, map[string]any{"label": "No", "description": "stop"}}}}})
				awaitThread(ctx, t, human, worker, "second pending question", questionSettled)
				managerCall, err = provider.Next(ctx.Done())
				if err != nil {
					t.Fatal(err)
				}
				managerCall.RespondToolCall("delegate_send", map[string]any{"to": worker, "input_mode": "start", "content": "SECOND-ANSWER", "client_mutation_id": newMutationID(t), "expected_instance_id": instance})
				for {
					call, err := provider.Next(ctx.Done())
					if err != nil {
						t.Fatal(err)
					}
					if call.Contains("CONTINUATION-WORKER") && call.Contains("SECOND-ANSWER") {
						workerCall = call
						break
					}
					call.RespondToolCall("communicate", communicateArgs("second answer admitted"))
				}
			}
			workerCall.RespondToolCall("communicate", communicateArgs("CONTINUATION-DONE"))
			// Both cases select communicate, so even the broken completion matcher
			// wakes the Manager. Inspect the durable terminal state, not its prose.
			for {
				call, err := provider.Next(ctx.Done())
				if err != nil {
					t.Fatal(err)
				}
				call.RespondToolCall("communicate", communicateArgs("worker event observed"))
				turns, err = readTranscriptTurns(ctx, human, worker, "")
				if err != nil {
					t.Fatal(err)
				}
				if workerTerminalAccepted(turns, "CONTINUATION-DONE") {
					break
				}
			}
			deadline := time.Now().Add(2 * time.Second)
			for {
				watches, err := clientRequest[appwire.SessionWatchesResponse](ctx, human, appwire.MethodEvenerThreadWatchesList, appwire.SessionActivityListParams{Ref: manager})
				if err != nil {
					t.Fatal(err)
				}
				if acceptanceWatchCompleted(watches, watchID) {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("accepted answer completion did not end watch: question=%s answer=%s watches=%+v", questionTurn, answerTurn, watches.Watches)
				}
				time.Sleep(20 * time.Millisecond)
			}
		}})
	}
	runCasesConcurrently(t, cases)
}

// questionSettled reports a pending question whose turn has ended. AskPending
// is published when ask_user runs, a round before the turn ends; a turn/start
// while ActiveTurnID is set is refused, so the answer must wait for the end.
func questionSettled(thread appwire.Thread) bool {
	return thread.Evener.AskPending && thread.Evener.ActiveTurnID == ""
}

type acceptanceManagerInputMutation struct {
	Mode         string
	MutationID   string
	Payload      string
	QueueEntryID string
}

// Runs inside the real SSH acceptance fixture with the worker held at the model
// boundary. Queue changes cannot be mistaken for normal next-turn consumption.
func acceptanceRemoteQueueControls(ctx context.Context, t *testing.T, provider *fakellm.Server, human *appwire.Client, manager, worker *fakellm.Call, localRef, target, instance, opening, task, expectedActor string) (*fakellm.Call, *fakellm.Call, []string, []acceptanceManagerInputMutation) {
	t.Helper()
	var mutationIDs []string
	var directInputs []acceptanceManagerInputMutation
	for _, tc := range []struct{ mode, payload string }{
		{mode: "queue", payload: "ACCEPT-REMOTE-MANAGER-QUEUED"},
		{mode: "steer", payload: "ACCEPT-REMOTE-MANAGER-STEERED"},
	} {
		mutationID := newMutationID(t)
		manager.RespondToolCall("delegate_send", map[string]any{"to": target, "input_mode": tc.mode, "content": tc.payload, "client_mutation_id": mutationID, "expected_instance_id": instance})
		var err error
		manager, err = provider.Next(ctx.Done())
		if err != nil || !manager.Contains(opening) {
			t.Fatalf("Manager %s input driver: call=%v err=%v", tc.mode, manager, err)
		}
		var result appwire.SessionOperationResponse
		if !managerToolResult(manager, &result) {
			t.Fatalf("Manager %s input attribution: result=%+v refusal=%s", tc.mode, result, managerToolRefusal(manager))
		}
		if result.Actor.Kind != "manager" || result.Actor.ManagerRef != expectedActor {
			t.Fatalf("Manager %s input attribution actor=%+v, want manager %s", tc.mode, result.Actor, expectedActor)
		}
		var receipt *appwire.MutationReceipt
		if tc.mode == "queue" && result.Queue != nil {
			receipt = &result.Queue.Receipt
		} else if tc.mode == "steer" && result.Steer != nil {
			receipt = &result.Steer.Receipt
		}
		targetRef, err := appwire.ParseRef(target)
		if err != nil {
			t.Fatal(err)
		}
		if receipt == nil || receipt.Disposition != appwire.MutationDispositionApplied || receipt.ClientMutationID != mutationID || receipt.ThreadID != targetRef.ThreadID {
			t.Fatalf("Manager %s input receipt: result=%+v", tc.mode, result)
		}
		direct := acceptanceManagerInputMutation{Mode: tc.mode, MutationID: mutationID, Payload: tc.payload}
		if tc.mode == "queue" {
			if len(receipt.QueueEntryIDs) != 1 {
				t.Fatalf("Manager queue receipt entry IDs: %+v", receipt)
			}
			direct.QueueEntryID = receipt.QueueEntryIDs[0]
			awaitQueueDepth(ctx, t, human, localRef, 1)
		}
		directInputs = append(directInputs, direct)
	}
	for _, action := range []string{"drain_queue", "promote_queued"} {
		queuedText := "ACCEPT-REMOTE-DRAIN-QUEUED"
		if action == "promote_queued" {
			queuedText = "ACCEPT-REMOTE-PROMOTE"
		}
		queued, err := clientRequest[appwire.TurnQueueResponse](ctx, human, appwire.MethodTurnQueue, appwire.TurnQueueParams{Ref: localRef, ExpectedInstanceID: instance, ClientMutationID: newMutationID(t), Input: []appwire.InputItem{{Type: "text", Text: queuedText}}})
		if err != nil || len(queued.Receipt.QueueEntryIDs) != 1 {
			t.Fatalf("seed remote queue: %+v %v", queued, err)
		}
		queueDepth := 1
		if action == "drain_queue" {
			queueDepth = 2 // Manager's queued input plus the preserved human-seeded entry.
		}
		queue := awaitQueueDepth(ctx, t, human, localRef, queueDepth)
		mutationID := newMutationID(t)
		mutationIDs = append(mutationIDs, mutationID)
		arguments := map[string]any{"ref": target, "expectedInstanceId": instance, "clientMutationId": mutationID}
		if action == "drain_queue" {
			arguments["expectedQueueRevision"] = queue.Revision
			arguments["input"] = []appwire.InputItem{{Type: "text", Text: "ACCEPT-REMOTE-DRAIN-INPUT"}}
		} else {
			arguments["index"] = 0
			arguments["expectedEntryId"] = queue.IDs[0]
		}
		manager.RespondToolCall("session_control", map[string]any{"action": action, "arguments": arguments})
		manager, err = provider.Next(ctx.Done())
		if err != nil || !manager.Contains(opening) {
			t.Fatalf("queue control driver: %v %v", manager, err)
		}
		passed := t.Run(action, func(t *testing.T) {
			var result appwire.SessionOperationResponse
			if !managerToolResult(manager, &result) || result.Control == nil {
				t.Fatalf("remote %s failed: refusal=%s", action, managerToolRefusal(manager))
			}
			var receipt appwire.MutationReceipt
			if action == "drain_queue" && result.Control.DrainQueue != nil {
				receipt = result.Control.DrainQueue.Receipt
			} else if action == "promote_queued" && result.Control.PromoteQueued != nil {
				receipt = result.Control.PromoteQueued.Receipt
			}
			if receipt.Disposition != appwire.MutationDispositionApplied {
				t.Fatalf("remote %s receipt: %+v", action, receipt)
			}
			after := awaitQueueDepth(ctx, t, human, localRef, 0)
			if after.Revision <= queue.Revision {
				t.Fatalf("queue revision did not advance: before=%+v after=%+v", queue, after)
			}
		})
		if !passed {
			// Leave the next case an independent queue even on a red run.
			if _, err := clientRequest[appwire.TurnCancelQueuedResponse](ctx, human, appwire.MethodTurnCancelQueued, appwire.TurnCancelQueuedParams{Ref: localRef, ExpectedInstanceID: instance, ClientMutationID: newMutationID(t), ExpectedEntryID: queue.IDs[0]}); err != nil {
				t.Fatal(err)
			}
		}
	}
	worker.RespondToolCall("task_list", map[string]any{})
	var err error
	worker, err = provider.Next(ctx.Done())
	if err != nil || !worker.Contains(task) {
		t.Fatalf("remote worker continuation: %v %v", worker, err)
	}
	for _, marker := range []string{"ACCEPT-REMOTE-DRAIN-QUEUED", "ACCEPT-REMOTE-DRAIN-INPUT", "ACCEPT-REMOTE-PROMOTE", "ACCEPT-REMOTE-MANAGER-QUEUED", "ACCEPT-REMOTE-MANAGER-STEERED"} {
		if !worker.Contains(marker) {
			t.Errorf("remote queue control did not deliver input %q to active worker", marker)
		}
	}
	return manager, worker, mutationIDs, directInputs
}

// Only the external provider is scripted. Both watches pass through the real
// Manager runtime, reverse transport, shared subscription and durable journal.
func TestE2E_ManagerWatchReplacement(t *testing.T) {
	e2ecap.RequireLoopbackBind(t)
	e2ecap.RequireProcessInspect(t)
	if testing.Short() {
		t.Skip("live-stack e2e: builds binaries and runs hub + daemons")
	}
	provider, err := fakellm.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(provider.Close)
	stack := startHubStack(t, provider)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	human := stack.dialRPC(ctx, t)
	worker := startLiveThread(ctx, t, human, stack, "REPLACE-WORKER")
	workerCall, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatal(err)
	}
	manager := startManagerThread(ctx, t, human, stack, "REPLACE-MANAGER")
	call, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatal(err)
	}
	var firstID, lastID string
	for i, hub := range []map[string]any{
		{"ref": worker, "events": []string{"question"}},
		{"ref": worker, "events": []string{"question"}},
		{"ref": worker, "completion": true},
	} {
		call.RespondToolCall("job_watch", map[string]any{"operation": "create", "hub": hub})
		call, err = provider.Next(ctx.Done())
		if err != nil {
			t.Fatal(err)
		}
		watches, err := clientRequest[appwire.SessionWatchesResponse](ctx, human, appwire.MethodEvenerThreadWatchesList, appwire.SessionActivityListParams{Ref: manager})
		if err != nil {
			t.Fatal(err)
		}
		active := 0
		for _, row := range watches.Watches {
			if row.State == appwire.SessionWatchStateArmed {
				active++
				lastID = row.Watch.ID
			}
		}
		if active != 1 {
			t.Fatalf("step %d active=%d watches=%+v", i, active, watches.Watches)
		}
		if i == 0 {
			firstID = lastID
		}
		if (lastID != firstID) != (i == 2) {
			t.Fatalf("step %d active=%s first=%s", i, lastID, firstID)
		}
	}
	call.RespondToolCall("communicate", communicateArgs("REPLACE-MANAGER-WAIT"))
	workerCall.RespondToolCall("communicate", communicateArgs("REPLACE-WORKER-DONE"))
	call, err = provider.Next(ctx.Done())
	if err != nil || !call.Contains("REPLACE-MANAGER") {
		t.Fatalf("completion wake: %v %v", call, err)
	}
	watches, err := clientRequest[appwire.SessionWatchesResponse](ctx, human, appwire.MethodEvenerThreadWatchesList, appwire.SessionActivityListParams{Ref: manager})
	if err != nil {
		t.Fatal(err)
	}
	if !acceptanceWatchCompleted(watches, lastID) {
		t.Fatalf("replacement did not complete: %+v", watches.Watches)
	}
	for _, row := range watches.Watches {
		if row.Watch.ID == firstID && (row.State != appwire.SessionWatchStateEnded || row.Watch.EndReason != "replaced") {
			t.Fatalf("old watch not durably replaced: %+v", row)
		}
	}
	call.RespondToolCall("communicate", communicateArgs("REPLACE-OBSERVED"))
}

// Only the external model is scripted. Both the owned child and the Manager's
// job_watch tool use real sessions, transcript projections and bound hub Watch.
type descendantWatchProvider struct {
	rootID       string
	mu           sync.Mutex
	steps        map[string]int
	childReady   chan string
	target       chan string
	release      chan struct{}
	terminal     chan struct{}
	lateTerminal bool
	wake         <-chan struct{}
	advanced     chan struct{}
	advancedOnce sync.Once
}

type descendantWatchEnvelope struct{ sessionTaskEnvelopeSource }

func (s descendantWatchEnvelope) SessionMeta() schema.SessionMeta { return s.sess.Meta() }

func (*descendantWatchProvider) Name() string { return "openai" }
func (*descendantWatchProvider) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}
func (p *descendantWatchProvider) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	if req.SessionID == "" {
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "descendant-watch-fixture"}}}}, nil
	}
	p.mu.Lock()
	step := p.steps[req.SessionID]
	p.steps[req.SessionID]++
	p.mu.Unlock()
	if req.SessionID == p.rootID {
		switch step {
		case 0:
			return activityRelayTool("delegate", map[string]any{"prompt": "descendant-watch-input", "delegation_allowance": 0}), nil
		case 1:
			select {
			case ref := <-p.target:
				return activityRelayTool("job_watch", map[string]any{"operation": "create", "hub": map[string]any{"ref": ref, "events": []string{"status", "communicate"}, "completion": true}}), nil
			case <-ctx.Done():
				return llm.Response{}, ctx.Err()
			}
		case 2:
			select {
			case <-p.wake:
				return activityRelayTool("job_watch", map[string]any{"operation": "list"}), nil
			case <-ctx.Done():
				return llm.Response{}, ctx.Err()
			}
		default:
			// Every later call is the one acknowledgement the Manager makes of a
			// wake. Which turn runs it is the session's choice: a managed-job
			// notification landing between the list round and the next one makes
			// the user turn yield to an EntryNotification turn, so the same
			// acknowledgement can be the user turn's fourth call, the notification
			// turn's first, or the turn this harness forces after the completion.
			// Scripting an exact turn count made the provider answer the model's
			// retry budget with an unexpected-step error when the yield landed.
			if step > 8 {
				return llm.Response{}, fmt.Errorf("unexpected Manager model call step %d", step)
			}
			p.advancedOnce.Do(func() { close(p.advanced) })
		}
	} else {
		switch step {
		case 0:
			select {
			case p.childReady <- req.SessionID:
			case <-ctx.Done():
				return llm.Response{}, ctx.Err()
			}
			select {
			case <-p.release:
			case <-ctx.Done():
				return llm.Response{}, ctx.Err()
			}
			if !p.lateTerminal {
				return activityRelayTool("communicate", map[string]any{"content": "descendant-watch-result", "next": "send_and_end_turn", "output": map[string]any{"message": "descendant-watch-result", "data": map[string]any{}, "artifacts": []string{}}}), nil
			}
			return activityRelayTool("communicate", map[string]any{"content": "descendant-watch-update", "next": "send_and_continue", "output": map[string]any{"message": "", "data": map[string]any{}, "artifacts": []string{}}}), nil
		case 1:
			if !p.lateTerminal {
				return llm.Response{}, fmt.Errorf("unexpected child model call step %d", step)
			}
			select {
			case <-p.terminal:
			case <-ctx.Done():
				return llm.Response{}, ctx.Err()
			}
			return activityRelayTool("communicate", map[string]any{"content": "descendant-watch-result", "next": "send_and_end_turn", "output": map[string]any{"message": "descendant-watch-result", "data": map[string]any{}, "artifacts": []string{}}}), nil
		default:
			return llm.Response{}, fmt.Errorf("unexpected child model call step %d", step)
		}
	}
	return activityRelayTool("communicate", map[string]any{"content": "descendant-watch-manager-idle", "next": "send_and_end_turn", "output": map[string]any{"message": "", "data": map[string]any{}, "artifacts": []string{}}}), nil
}

func TestE2E_ManagerOwnedDescendantWatch(t *testing.T) {
	for _, tc := range []struct {
		name              string
		missingGeneration bool
		lateTerminal      bool
	}{
		{name: "authoritative"},
		{name: "late-terminal", lateTerminal: true},
		{name: "missing-generation-refused", missingGeneration: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testManagerOwnedDescendantWatch(t, tc.missingGeneration, tc.lateTerminal)
		})
	}
}

func testManagerOwnedDescendantWatch(t *testing.T, missingGeneration, lateTerminal bool) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	stateDir := filepath.Join(t.TempDir(), "project-descendant-watch-0000000000")
	workDir, runDir := t.TempDir(), t.TempDir()
	wakes := make(chan struct{}, 32)
	notified := make(chan struct{}, 1)
	script := &descendantWatchProvider{steps: map[string]int{}, childReady: make(chan string, 1), target: make(chan string, 1), release: make(chan struct{}), terminal: make(chan struct{}), lateTerminal: lateTerminal, wake: wakes, advanced: make(chan struct{})}
	llmClient := llm.NewClient()
	llmClient.Register(script)
	sess, err := agent.NewSession(llmClient, provider.NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(workDir), agent.SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1, Manager: true, Sandbox: "off", AgentsDocPath: filepath.Join(workDir, "absent-AGENTS.md")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sess.Close)
	rootID := sess.ID()
	script.rootID = rootID
	daemon := daemonserver.NewServer(daemonserver.ServerConfig{})
	t.Cleanup(daemon.Close)
	t.Cleanup(func() { _ = daemon.AppServer().Shutdown(context.Background()) })
	prepared, err := daemonserver.PrepareAppIdentityForRef("local", rootID, "local:"+rootID, sess.TranscriptPath())
	if err != nil {
		t.Fatal(err)
	}
	generation, err := schema.NextBootGeneration(stateDir, rootID, 0)
	if err != nil {
		t.Fatal(err)
	}
	daemon.WireTranscriptHistory(sess)
	daemon.SetSessionTools(func() *agent.Session { return sess })
	boot := appwire.BootGeneration(generation)
	if missingGeneration {
		boot = ""
	}
	daemon.ReplaceAppIdentity(prepared.WithRecordedLength(sess.TranscriptRecordedLength()).WithBootGeneration(boot), nil)
	seedDaemonStatus(daemon, daemonserver.StatusInfo{SessionID: rootID, State: "idle", WorkingDir: workDir})
	daemon.SetThreadEnvelopeSource(descendantWatchEnvelope{sessionTaskEnvelopeSource{sess: sess}})
	daemon.RefreshThreadEnvelope()
	daemon.SetDescendantTranscriptPathFunc(func(id string) string { return filepath.Join(stateDir, "sessions", id+".transcript.jsonl") })
	sess.SetDescendantEventFunc(func(event events.SessionEvent) { daemon.RecordDescendantAppEvent(rootID, event) })
	results := make(chan events.ToolCallEndData, 4)
	sess.ConsumeEventsLossless(func(event events.SessionEvent) {
		daemonserver.BridgeEvent(daemon, event, nil)
		if data, ok := event.Data.(events.ToolCallEndData); ok && data.ToolName == "job_watch" {
			results <- data
		}
	}, func() {})
	sess.SetNotifyFunc(func() {
		select {
		case wakes <- struct{}{}:
		default:
		}
		select {
		case notified <- struct{}{}:
		default:
		}
	})
	daemonHTTP := httptest.NewServer(http.HandlerFunc(daemon.AppServer().ServeWebSocket))
	t.Cleanup(daemonHTTP.Close)
	entry := rendezvous.Entry{PID: os.Getpid(), Protocol: appwire.ProtocolVersion, Endpoint: daemonHTTP.URL, SourceID: "local", ThreadID: rootID, SessionID: rootID, InstanceID: rootID, WorkspaceRef: "local:" + rootID, WorkingDir: workDir, StateDir: stateDir}
	if _, err := rendezvous.Write(runDir, entry); err != nil {
		t.Fatal(err)
	}
	roster := hubcore.NewRoster(runDir, &hubcore.StatusProber{})
	if err := roster.RefreshAndWait(ctx); err != nil {
		t.Fatal(err)
	}
	cfg := testWebConfig(t, hubcore.WebConfig{StateDir: stateDir, RunDir: runDir, Past: closeOnCleanup(t, hubcore.NewPastIndex(stateDir)), Roster: roster, ResumeLocks: hubcore.NewResumeLocks()})
	sources := newHubSourceRegistry(cfg)
	server := newHubAppServer(cfg, sources)
	t.Cleanup(func() { _ = server.Shutdown(context.Background()) })
	var local *appsource.LocalDaemonSource
	for _, source := range sources.All() {
		if source, ok := source.(*appsource.LocalDaemonSource); ok {
			local = source
		}
	}
	if local == nil {
		t.Fatal("missing local source")
	}
	bound := &boundSessionOperations{owner: &sessionOperations{cfg: cfg, sources: sources, server: server}, local: local, binding: appwire.SessionBinding{Ref: "local:" + rootID, InstanceID: rootID, BindingID: "descendant-watch-binding"}}
	sess.SetHubClient(bound)
	done := make(chan error, 1)
	var turns sync.WaitGroup
	turns.Go(func() {
		_, err := sess.ProcessInput(ctx, "descendant-watch-root", nil)
		done <- err
	})
	t.Cleanup(func() { cancel(); turns.Wait(); sess.Close() })
	var childID string
	select {
	case childID = <-script.childReady:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	childRef := "local:" + childID
	// Refresh the real roster. Its public list row retains the root daemon's
	// instance while naming the child session and canonical child ref.
	if err := roster.RefreshAndWait(ctx); err != nil {
		t.Fatal(err)
	}
	hubHTTP := httptest.NewServer(http.HandlerFunc(server.ServeWebSocket))
	t.Cleanup(hubHTTP.Close)
	human := dialHubRPC(t, hubHTTP)
	t.Cleanup(func() { _ = human.Close() })
	if _, err := human.Initialize(ctx, appwire.InitializeParams{}); err != nil {
		t.Fatal(err)
	}
	listed, err := human.ThreadList(ctx, appwire.ThreadListParams{})
	if err != nil {
		t.Fatal(err)
	}
	var child appwire.Thread
	for _, thread := range listed.Data {
		if thread.ID == childID {
			child = thread
		}
	}
	if child.ID != childID || child.Evener.Ref != childRef || child.Evener.InstanceID != rootID {
		t.Fatalf("public child list identity=%+v", child)
	}
	updates, err := bound.Watch(ctx, appwire.SessionWatchRequest{Ref: childRef, Events: []string{"status", "communicate"}, Completion: true})
	if err != nil {
		t.Fatal(err)
	}
	var first appwire.SessionWatchUpdate
	select {
	case first = <-updates:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// Do not stop at a missing snapshot field: exercise job_watch's real gate too.
	script.target <- childRef
	var result events.ToolCallEndData
	select {
	case result = <-results:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if missingGeneration {
		if first.Metadata.InstanceID != rootID || first.Metadata.GenerationID != "" || result.Error == "" {
			t.Fatalf("missing generation admitted: metadata=%+v result=%+v", first.Metadata, result)
		}
		page, err := sess.ListActivityWatches(ctx, appwire.SessionActivityListParams{Ref: "local:" + rootID})
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Watches) != 0 {
			t.Fatalf("rejected registration installed watches: %+v", page.Watches)
		}
		return
	}
	if result.Error != "" {
		t.Fatalf("Manager job_watch failed: error=%q state=%s; real daemon metadata=%+v", result.Error, result.ToolState, first.Metadata)
	}
	var registration struct {
		WatchID  string `json:"watch_id"`
		Watching bool   `json:"watching"`
	}
	if err := json.Unmarshal(result.ToolState, &registration); err != nil {
		t.Fatal(err)
	}
	if registration.WatchID == "" || !registration.Watching {
		t.Fatalf("watch registration=%s", result.ToolState)
	}
	wantBoot := appwire.BootGeneration(generation) + "@" + rootID
	if first.Snapshot == nil || first.Metadata.Ref != childRef || first.Metadata.InstanceID != rootID || first.Metadata.GenerationID != wantBoot || first.Snapshot.Thread.Evener.InstanceID != child.Evener.InstanceID || first.Snapshot.BootGeneration != wantBoot {
		t.Fatalf("watch/list identity mismatch: metadata=%+v snapshot=%+v list=%+v", first.Metadata, first.Snapshot, child)
	}
	awaitChildCommunicate := func(endTurn bool) {
		for {
			select {
			case update, ok := <-updates:
				if !ok {
					t.Fatalf("watch ended before the child communicate (end_turn=%v)", endTurn)
				}
				if update.Event == "communicate" && update.Metadata.EndTurn == endTurn {
					if update.Metadata.Ref != childRef || update.Metadata.InstanceID != rootID || update.Metadata.GenerationID != wantBoot {
						t.Fatalf("child communicate identity=%+v", update.Metadata)
					}
					return
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
	}
	// Discard any wake from before the child produced its communicate.
	select {
	case <-notified:
	default:
	}
	close(script.release)
	awaitChildCommunicate(!lateTerminal)
	// The child's communicate wakes the actual Manager consumer. Let the
	// Manager's turn finish; in the late-terminal variant the accepted terminal
	// follows and is delivered by a later notification turn, the one the
	// serving loop's guaranteed wake runs.
	select {
	case <-script.advanced:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Manager turn: %v", err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if lateTerminal {
		// Discard the first communicate's wake: the wait below is for the
		// accepted terminal's own notification wake.
		select {
		case <-notified:
		default:
		}
		close(script.terminal)
		awaitChildCommunicate(true)
	}
	// The terminal send and the watch clear are one durable batch
	// (endHubWatch), so an ended watch already owns its pending completion
	// frame; the wake below only has to deliver it.
	awaitActivityRelayCondition(ctx, t, func() bool {
		page, err := sess.ListActivityWatches(ctx, appwire.SessionActivityListParams{Ref: "local:" + rootID})
		if err != nil {
			t.Fatal(err)
		}
		return acceptanceWatchCompleted(page, registration.WatchID)
	}, "completed manager watch")
	select {
	case <-notified:
	case <-ctx.Done():
		t.Fatalf("Manager notification wake for accepted child completion never arrived: %v", ctx.Err())
	}
	// The serving loop turns that wake into an EntryNotification turn. This
	// harness drives the Manager directly and has no serving loop, so run it
	// here; without it the completion frame stays pending and its receipt is
	// never observable.
	if _, err := sess.ProcessInputKind(ctx, "", nil, agent.EntryNotification); err != nil {
		t.Fatalf("Manager notification wake: %v", err)
	}
	journalPath := filepath.Join(stateDir, "sessions", rootID, "jobs.jsonl")
	// The watch has already ended, so its terminal pending send is durable and
	// only the Manager's receipt can still appear. The public delivery counter is
	// not the completion contract; the journaled receipt is. The accepted
	// terminal can supersede the communicate event's wake, so that receipt is
	// order-dependent: the communicate frame itself was asserted on the
	// observation stream above, and the completion receipt is the wake the
	// Manager must always receive.
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for !managerWatchReceipt(journalPath, registration.WatchID, "completed: accepted terminal done") {
		select {
		case <-ctx.Done():
			dumpCtx, cancelDump := context.WithTimeout(context.Background(), time.Second)
			page, err := sess.ListActivityWatches(dumpCtx, appwire.SessionActivityListParams{Ref: "local:" + rootID})
			cancelDump()
			if err != nil {
				t.Fatalf("waiting for completed watch receipt: %v; list watches: %v; journal=%s", ctx.Err(), err, managerWatchJournalSnapshot(journalPath, registration.WatchID))
			}
			t.Fatalf("waiting for completed watch receipt: %v; watches=%+v; journal=%s", ctx.Err(), page.Watches, managerWatchJournalSnapshot(journalPath, registration.WatchID))
		case <-ticker.C:
		}
	}
	page, err := sess.ListActivityWatches(ctx, appwire.SessionActivityListParams{Ref: "local:" + rootID})
	if err != nil {
		t.Fatal(err)
	}
	for _, watch := range page.Watches {
		if watch.Watch.ID == registration.WatchID {
			if watch.State != appwire.SessionWatchStateEnded || watch.Watch.EndReason != "completed" {
				t.Fatalf("completed Manager watch state=%s reason=%q", watch.State, watch.Watch.EndReason)
			}
			t.Logf("Manager watch %s delivered child event and completion: child=%s instance=%s boot=%s deliveries=%d", registration.WatchID, childRef, rootID, wantBoot, watch.Watch.Deliveries)
			return
		}
	}
	t.Fatalf("Manager did not consume child watch delivery: %+v", page)
}

type watchSendJournalRecord struct {
	Kind          string
	DeliveryID    string
	TriggerReason string
	UpdateSeq     uint64
}

// watchSendJournalRecords decodes every watch-send record for watchID. The
// journal is read whole: an unterminated final line is still a record.
func watchSendJournalRecords(journalPath, watchID string) ([]watchSendJournalRecord, error) {
	journal, err := os.ReadFile(journalPath)
	if err != nil {
		return nil, err
	}
	var rows []watchSendJournalRecord
	for line := range bytes.SplitSeq(journal, []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}
		var record struct {
			Kind      string `json:"kind"`
			WatchSend *struct {
				Key struct {
					WatchID string `json:"watch_id"`
				} `json:"key"`
				DeliveryID    string `json:"delivery_id"`
				TriggerReason string `json:"trigger_reason"`
				UpdateSeq     uint64 `json:"update_seq"`
			} `json:"watch_send"`
		}
		if json.Unmarshal(line, &record) != nil || record.WatchSend == nil || record.WatchSend.Key.WatchID != watchID {
			continue
		}
		rows = append(rows, watchSendJournalRecord{
			Kind:          record.Kind,
			DeliveryID:    record.WatchSend.DeliveryID,
			TriggerReason: record.WatchSend.TriggerReason,
			UpdateSeq:     record.WatchSend.UpdateSeq,
		})
	}
	return rows, nil
}

func managerWatchReceipt(journalPath, watchID, triggerReason string) bool {
	rows, err := watchSendJournalRecords(journalPath, watchID)
	if err != nil {
		return false
	}
	for _, row := range rows {
		if row.Kind == "watch_send_delivered" && row.TriggerReason == triggerReason {
			return true
		}
	}
	return false
}

// managerWatchJournalSnapshot lists every watch-send record for watchID, so a
// missing completion receipt names what was recorded instead.
func managerWatchJournalSnapshot(journalPath, watchID string) string {
	rows, err := watchSendJournalRecords(journalPath, watchID)
	if err != nil {
		return "read journal: " + err.Error()
	}
	if len(rows) == 0 {
		return "none"
	}
	parts := make([]string, 0, len(rows))
	for _, row := range rows {
		parts = append(parts, fmt.Sprintf("%s delivery=%s seq=%d trigger=%q", row.Kind, row.DeliveryID, row.UpdateSeq, row.TriggerReason))
	}
	return strings.Join(parts, "; ")
}
