package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/internal/e2ecap"
	"primeradiant.com/evener/test/e2e/fakellm"
)

// The only script is at the model boundary. Creation, input, subscription,
// question delivery and history are the real hub and daemon paths.
func TestE2E_ManagerLocalQuestionLoop(t *testing.T) {
	e2ecap.RequireLoopbackBind(t)
	e2ecap.RequireProcessInspect(t)
	if testing.Short() {
		t.Skip("live-stack e2e: builds binaries and runs a hub + daemons")
	}
	provider, err := fakellm.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(provider.Close)
	stack := startHubStack(t, provider)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	client := stack.dialRPC(ctx, t)
	const managerOpening = "EVENER-MANAGER-OPENING-4D"
	const workerTask = "EVENER-WORKER-TASK-4D"
	const question = "EVENER-WORKER-QUESTION-4D"
	const answer = "EVENER-MANAGER-ANSWER-4D"
	const result = "EVENER-WORKER-RESULT-4D"
	const ownedTask = "EVENER-OWNED-TASK-4D"
	const ownedReport = "EVENER-OWNED-REPORT-4D"
	managerRef := startManagerThread(ctx, t, client, stack, managerOpening)
	opening, err := provider.Next(ctx.Done())
	if err != nil || !opening.Contains(managerOpening) {
		t.Fatalf("manager opening request: call=%v err=%v", opening, err)
	}
	opening.RespondToolCall("delegate", map[string]any{
		"prompt": workerTask,
		"hub": map[string]any{
			"cwd": stack.workDir, "model": stack.model,
			"watch": map[string]any{"events": []string{"question", "communicate"}, "completion": true},
		},
	})
	var workerRef, workerInstance, watchID string
	var workerFirst *fakellm.Call
	// The new worker can reach its provider before the manager receives the
	// delegate tool result. Identify rounds by the user data, not timing.
	for workerFirst == nil || workerRef == "" {
		call, nextErr := provider.Next(ctx.Done())
		if nextErr != nil {
			t.Fatal(nextErr)
		}
		if call.Contains(workerTask) {
			workerFirst = call
			continue
		}
		if !call.Contains(managerOpening) {
			t.Fatalf("unexpected provider request: %v", call.Texts())
		}
		var outcome struct {
			Created appwire.ManagerView `json:"created"`
			Watch   struct {
				WatchID string `json:"watch_id"`
			} `json:"watch"`
			Input struct {
				Disposition string `json:"disposition"`
			} `json:"input"`
		}
		if !managerToolResult(call, &outcome) || outcome.Created.Ref == "" || outcome.Created.InstanceID == "" || outcome.Watch.WatchID == "" || outcome.Input.Disposition != string(appwire.MutationDispositionApplied) {
			t.Fatalf("creation, watch and input were not each reported: %+v, messages=%v", outcome, call.Texts())
		}
		workerRef, workerInstance, watchID = outcome.Created.Ref, outcome.Created.InstanceID, outcome.Watch.WatchID
		call.RespondToolCall("communicate", communicateArgs("worker started"))
	}
	t.Cleanup(func() {
		shutdownCtx, done := context.WithTimeout(context.Background(), 20*time.Second)
		defer done()
		if _, err := clientRequest[appwire.EmptyResponse](shutdownCtx, client, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: workerRef}); err != nil {
			t.Errorf("worker shutdown: %v", err)
		}
	})
	var worker appwire.Thread
	awaitThread(ctx, t, client, workerRef, "independent worker", func(thread appwire.Thread) bool {
		worker = thread
		return thread.Evener.InstanceID == workerInstance
	})
	if worker.Evener.Kind == "subagent" || worker.Evener.Manager || worker.Evener.ParentRef != "" || worker.Evener.Ref == managerRef {
		t.Fatalf("worker is not an independent top-level session: %+v", worker.Evener)
	}
	workerFirst.RespondToolCall("ask_user", map[string]any{"questions": []any{map[string]any{"question": question, "options": []any{map[string]any{"label": "Proceed", "description": "Continue the task"}, map[string]any{"label": "Wait", "description": "Do not continue"}}}}})
	awaitThread(ctx, t, client, workerRef, "worker question", func(thread appwire.Thread) bool {
		return thread.Evener.AskPending && thread.Evener.PendingQuestion != nil && thread.Evener.PendingQuestion.Question == question
	})
	// There is no browser subscriber. The watch must wake the manager with the
	// question so its next tool call can answer through the human input owner.
	questionRound, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatalf("manager was not woken for the question: %v", err)
	}
	if !questionRound.Contains(watchID) {
		t.Fatal("manager did not receive its question watch notification")
	}
	questionRound.RespondToolCall("delegate", map[string]any{"prompt": ownedTask})
	ownedReportSeen := false
	ownedReportAcknowledged := false
	for !ownedReportSeen {
		call, nextErr := provider.Next(ctx.Done())
		if nextErr != nil {
			t.Fatal(nextErr)
		}
		if !call.Contains(managerOpening) {
			if !call.Contains(ownedTask) {
				t.Fatalf("unexpected owned delegate request: %v", call.Texts())
			}
			call.RespondToolCall("communicate", communicateArgs(ownedReport))
			continue
		}
		if !call.Contains(ownedReport) {
			call.RespondToolCall("communicate", communicateArgs("owned delegate launched"))
			continue
		}
		// An owned delegate's report is not an answer to another, independent
		// worker's pending question. Only Manager input can answer that ask.
		read, readErr := clientRequest[appwire.ThreadReadResponse](ctx, client, appwire.MethodThreadRead, appwire.ThreadReadParams{Ref: workerRef})
		if readErr != nil {
			t.Fatal(readErr)
		}
		ownedReportAcknowledged = !read.Thread.Evener.AskPending || read.Thread.Evener.PendingQuestion == nil || read.Thread.Evener.PendingQuestion.Question != question
		if ownedReportAcknowledged {
			t.Fatalf("owned delegate report dismissed the worker question: %+v", read.Thread.Evener.PendingQuestion)
		}
		ownedReportSeen = true
		call.RespondToolCall("job_status", map[string]any{"hub": map[string]any{"ref": workerRef}})
	}
	statusRound, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatal(err)
	}
	var status appwire.SessionOperationResponse
	if !managerToolResult(statusRound, &status) || status.Read == nil || !status.Read.Thread.Evener.AskPending || status.Read.Thread.Evener.PendingQuestion == nil || status.Read.Thread.Evener.PendingQuestion.Question != question {
		t.Fatalf("manager status did not see the question: %+v", status.Read)
	}
	statusRound.RespondToolCall("delegate_send", map[string]any{
		"to": workerRef, "input_mode": "start", "content": answer,
		"client_mutation_id": newMutationID(t), "expected_instance_id": workerInstance,
	})
	var answered *fakellm.Call
	for answered == nil {
		call, nextErr := provider.Next(ctx.Done())
		if nextErr != nil {
			t.Fatal(nextErr)
		}
		if call.Contains(managerOpening) {
			call.RespondToolCall("communicate", communicateArgs("answer sent"))
		} else if call.Contains(answer) && call.Contains(workerTask) {
			answered = call
		} else {
			t.Fatalf("unexpected call after answer: %v", call.Texts())
		}
	}
	beforeResult, err := readTranscriptTurns(ctx, client, managerRef, "")
	if err != nil {
		t.Fatal(err)
	}
	beforeNotices := managerWatchNotices(beforeResult, watchID)
	answered.RespondToolCall("communicate", communicateArgs(result))
	// The Manager's completion watch is emitted only after the worker's
	// accepted terminal record. Await that causal signal before reading history.
	for {
		resultRound, nextErr := provider.Next(ctx.Done())
		if nextErr != nil || !resultRound.Contains(managerOpening) || !resultRound.Contains(watchID) {
			t.Fatalf("Manager did not receive the worker watch after its result: err=%v, call=%v", nextErr, resultRound)
		}
		if strings.Contains(strings.Join(resultRound.Texts(), "\n"), "completed: accepted terminal done") {
			resultRound.RespondToolCall("communicate", communicateArgs("result observed"))
			break
		}
		// The question may already have emitted another status transition when
		// the answer arrived. That notice cannot answer a question or substitute
		// for the later accepted terminal completion.
		resultRound.RespondToolCall("communicate", communicateArgs("late question notice"))
	}
	workerTurns, err := readTranscriptTurns(ctx, client, workerRef, "")
	if err != nil {
		t.Fatal(err)
	}
	answerInWorkerHistory := false
	for _, turn := range workerTurns {
		for _, item := range turn.Items {
			if item.Text == answer && item.Actor != nil && item.Actor.Kind == "manager" && item.Actor.ManagerRef == managerRef {
				answerInWorkerHistory = true
			}
		}
	}
	managerTurns, err := readTranscriptTurns(ctx, client, managerRef, "")
	if err != nil {
		t.Fatal(err)
	}
	resultInManagerHistory := managerWatchNotices(managerTurns, watchID) > beforeNotices
	terminalAccepted := workerTerminalAccepted(workerTurns, result)
	if !ownedReportSeen || !answerInWorkerHistory || !terminalAccepted || !resultInManagerHistory || ownedReportAcknowledged {
		t.Fatalf("incomplete independent loop: answerInWorkerHistory=%v terminalAccepted=%v resultInManagerHistory=%v beforeNotices=%d afterNotices=%d ownedReportAcknowledged=%v worker=%v manager=%v", answerInWorkerHistory, terminalAccepted, resultInManagerHistory, beforeNotices, managerWatchNotices(managerTurns, watchID), ownedReportAcknowledged, managerItemSummary(workerTurns), managerItemSummary(managerTurns))
	}
}

// The browser never subscribes to the worker. Its Manager watch is attached
// before the first prompt, and is the only subscriber eligible to receive a
// sandbox card. A real restricted file-tool denial must block until the
// Manager resolves it through the daemon's approval owner.
func TestE2E_ManagerNoBrowserSandboxApproval(t *testing.T) {
	e2ecap.RequireLoopbackBind(t)
	e2ecap.RequireProcessInspect(t)
	if testing.Short() {
		t.Skip("live-stack e2e: builds binaries and runs a hub + daemons")
	}
	provider, err := fakellm.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(provider.Close)
	stack := startHubStack(t, provider)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	client := stack.dialRPC(ctx, t)
	// The Manager runs under the host's restricted policy, and its
	// independently created worker inherits the same real restricted backend.
	if _, err := clientRequest[appwire.LaunchConfigResolved](ctx, client, appwire.MethodEvenerLaunchSetLayer, appwire.LaunchConfigSetLayerParams{
		CWD: stack.workDir, Layer: "global", Config: appwire.LaunchConfigLayer{Sandbox: "restricted"},
	}); err != nil {
		t.Fatal(err)
	}
	const managerOpening = "EVENER-MANAGER-APPROVAL-4D"
	const workerTask = "EVENER-WORKER-APPROVAL-TASK-4D"
	const approvedContent = "EVENER-MANAGER-APPROVED-WRITE-4D\n"
	const result = "EVENER-WORKER-APPROVAL-DONE-4D"
	outside := filepath.Join(t.TempDir(), "approval-target.txt")
	if err := os.WriteFile(outside, []byte("before approval\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	managerRef := startManagerThreadWithSandbox(ctx, t, client, stack, managerOpening, "restricted")
	opening, err := provider.Next(ctx.Done())
	if err != nil || !opening.Contains(managerOpening) {
		t.Fatalf("manager opening request: call=%v err=%v", opening, err)
	}
	opening.RespondToolCall("delegate", map[string]any{
		"prompt": workerTask,
		"hub": map[string]any{
			"cwd": stack.workDir, "model": stack.model,
			"watch": map[string]any{"events": []string{"approval"}, "completion": true},
		},
	})
	var workerFirst *fakellm.Call
	var workerRef, workerInstance, watchID string
	for workerFirst == nil || workerRef == "" {
		call, nextErr := provider.Next(ctx.Done())
		if nextErr != nil {
			t.Fatal(nextErr)
		}
		if call.Contains(workerTask) {
			workerFirst = call
			continue
		}
		if !call.Contains(managerOpening) {
			t.Fatalf("unexpected provider request: %v", call.Texts())
		}
		var outcome struct {
			Created struct {
				Status string `json:"status"`
				appwire.ManagerView
			} `json:"created"`
			Watch struct {
				Status  string `json:"status"`
				WatchID string `json:"watch_id"`
			} `json:"watch"`
			Input struct {
				Status string `json:"status"`
			} `json:"input"`
		}
		if !managerToolResult(call, &outcome) || outcome.Created.Status != "created" || outcome.Created.Ref == "" || outcome.Created.InstanceID == "" || outcome.Watch.Status != "attached" || outcome.Watch.WatchID == "" || outcome.Input.Status != "submitted" {
			t.Fatalf("creation, watch and input did not succeed in order: %+v, messages=%v", outcome, call.Texts())
		}
		workerRef, workerInstance, watchID = outcome.Created.Ref, outcome.Created.InstanceID, outcome.Watch.WatchID
		call.RespondToolCall("communicate", communicateArgs("worker launched"))
	}
	t.Cleanup(func() {
		shutdownCtx, done := context.WithTimeout(context.Background(), 20*time.Second)
		defer done()
		if _, err := clientRequest[appwire.EmptyResponse](shutdownCtx, client, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: workerRef}); err != nil {
			t.Errorf("worker shutdown: %v", err)
		}
	})
	var worker appwire.Thread
	awaitThread(ctx, t, client, workerRef, "restricted independent worker", func(thread appwire.Thread) bool {
		worker = thread
		return thread.Evener.InstanceID == workerInstance && thread.Evener.Access != nil
	})
	if worker.Evener.Kind == "subagent" || worker.Evener.Manager || worker.Evener.ParentRef != "" || worker.Evener.Ref == managerRef || worker.Evener.Access.Sandbox != "restricted" {
		t.Fatalf("worker is not an independent restricted session: %+v", worker.Evener)
	}
	workerFirst.RespondToolCall("write_file", map[string]any{"file_path": outside, "content": approvedContent})
	approvalRound, err := provider.Next(ctx.Done())
	if err != nil || !approvalRound.Contains(managerOpening) || !approvalRound.Contains(watchID) || !strings.Contains(strings.Join(approvalRound.Texts(), "\n"), ":approval") {
		t.Fatalf("Manager did not receive the first-turn sandbox approval watch: call=%v err=%v", approvalRound, err)
	}
	approvalRound.RespondToolCall("job_status", map[string]any{"hub": map[string]any{"ref": workerRef}})
	statusRound, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatal(err)
	}
	var status appwire.SessionOperationResponse
	if !managerToolResult(statusRound, &status) || status.Read == nil || len(status.Read.Thread.Evener.PendingEscalations) != 1 {
		t.Fatalf("Manager status did not expose pending sandbox approval: read=%+v messages=%v", status.Read, statusRound.Texts())
	}
	// The card names where the approved write lands: the temp dir's symlinks
	// resolved (macOS's /var → /private/var), with the worker's own spelling
	// noted whenever resolution changed it.
	resolvedDir, err := filepath.EvalSymlinks(filepath.Dir(outside))
	if err != nil {
		t.Fatal(err)
	}
	wantTarget, wantRequested := filepath.Join(resolvedDir, filepath.Base(outside)), ""
	if wantTarget != outside {
		wantRequested = outside
	}
	escalation := status.Read.Thread.Evener.PendingEscalations[0]
	if escalation.EscalationID == "" || escalation.DeniedPath != wantTarget || escalation.RequestedPath != wantRequested || escalation.Tool != "write_file" {
		t.Fatalf("approval does not belong to worker's denied write (want target %q requested as %q): %+v", wantTarget, wantRequested, escalation)
	}
	if data, err := os.ReadFile(outside); err != nil || string(data) != "before approval\n" {
		t.Fatalf("worker wrote before approval: data=%q err=%v", data, err)
	}
	statusRound.RespondToolCall("session_control", map[string]any{
		"action": "approval", "arguments": map[string]any{"ref": workerRef, "escalationId": escalation.EscalationID, "approve": true},
	})
	var workerAfter *fakellm.Call
	controlConfirmed := false
	for workerAfter == nil || !controlConfirmed {
		call, nextErr := provider.Next(ctx.Done())
		if nextErr != nil {
			t.Fatal(nextErr)
		}
		if call.Contains(managerOpening) {
			var control appwire.SessionOperationResponse
			if !managerToolResult(call, &control) || control.Control == nil || control.Control.Actor.Kind != "manager" || control.Control.Actor.ManagerRef != managerRef {
				t.Fatalf("approval was not accepted as Manager: response=%+v messages=%v", control, call.Texts())
			}
			controlConfirmed = true
			call.RespondToolCall("communicate", communicateArgs("approval granted"))
		} else if call.Contains(workerTask) {
			workerAfter = call
		} else {
			t.Fatalf("unexpected provider request after approval: %v", call.Texts())
		}
	}
	if data, err := os.ReadFile(outside); err != nil || string(data) != approvedContent {
		t.Fatalf("approved sandbox write did not execute: data=%q err=%v", data, err)
	}
	workerAfter.RespondToolCall("communicate", communicateArgs(result))
	completionRound, err := provider.Next(ctx.Done())
	if err != nil || !completionRound.Contains(managerOpening) || !completionRound.Contains(watchID) || !strings.Contains(strings.Join(completionRound.Texts(), "\n"), "completed: accepted terminal done") {
		t.Fatalf("Manager did not receive accepted worker completion: call=%v err=%v", completionRound, err)
	}
	completionRound.RespondToolCall("communicate", communicateArgs("worker complete"))
	turns, err := readTranscriptTurns(ctx, client, workerRef, "")
	if err != nil {
		t.Fatal(err)
	}
	decisions := 0
	for _, turn := range turns {
		for _, item := range turn.Items {
			if item.EventKind != appwire.ThreadItemEventKindApprovalDecision {
				continue
			}
			decisions++
			if item.Actor == nil || item.Actor.Kind != "manager" || item.Actor.ManagerRef != managerRef {
				t.Fatalf("approval decision attributed to someone other than Manager: %+v", item)
			}
		}
	}
	if decisions != 1 || !workerTerminalAccepted(turns, result) {
		t.Fatalf("worker approval/terminal record: decisions=%d terminal=%v turns=%v", decisions, workerTerminalAccepted(turns, result), managerItemSummary(turns))
	}
}

// TestE2E_UnwatchedSessionToolsRelayDoesNotRaiseApproval checks that a retained
// binding relay alone cannot make an unwatched interactive session wait for an
// approval card that has no consumer.
func TestE2E_UnwatchedSessionToolsRelayDoesNotRaiseApproval(t *testing.T) {
	e2ecap.RequireLoopbackBind(t)
	e2ecap.RequireProcessInspect(t)
	if testing.Short() {
		t.Skip("live-stack e2e: builds binaries and runs a hub + daemon")
	}
	provider, err := fakellm.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(provider.Close)
	stack := startHubStack(t, provider)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	client := stack.dialRPC(ctx, t)
	if _, err := clientRequest[appwire.LaunchConfigResolved](ctx, client, appwire.MethodEvenerLaunchSetLayer, appwire.LaunchConfigSetLayerParams{
		CWD: stack.workDir, Layer: "global", Config: appwire.LaunchConfigLayer{Sandbox: "restricted"},
	}); err != nil {
		t.Fatal(err)
	}
	const opening = "UNWATCHED-RELAY-CURABLE-DENIAL"
	// thread/start attaches live updates on the STARTING client's connection,
	// so a session is only genuinely unwatched once that client disconnects:
	// start through a dedicated client and close it, or the harness itself
	// would hold the very subscription this test asserts is absent.
	starter := stack.dialRPC(ctx, t)
	started, err := clientRequest[appwire.ThreadStartResponse](ctx, starter, appwire.MethodThreadStart, appwire.ThreadStartParams{
		Harness: "evener", CWD: stack.workDir, Model: stack.model,
		Input: []appwire.InputItem{{Type: "text", Text: opening}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := starter.Close(); err != nil {
		t.Fatal(err)
	}
	ref := started.Thread.Evener.Ref
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cleanupCancel()
		if _, err := clientRequest[appwire.EmptyResponse](cleanupCtx, client, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: ref}); err != nil {
			t.Errorf("unwatched session shutdown: %v", err)
		}
	})
	call := typedStopNext(ctx, t, provider)
	if !call.Contains(opening) {
		t.Fatalf("interactive session did not reach provider: %v", call.Texts())
	}
	outside := filepath.Join(t.TempDir(), "unwatched-denial-target.txt")
	// The start-attach retires its subscription only after the starter's
	// disconnect reaches the relay's idle tick (250ms) and the withdrawal
	// completes; the model round is held until after that, so the denial is
	// evaluated with the count the unwatched session actually has.
	time.Sleep(2 * time.Second)
	call.RespondToolCall("write_file", map[string]any{"file_path": outside, "content": "must remain denied"})
	// No ThreadRead subscription, browser, or Manager watch is attached while the
	// denial is evaluated. The next model round proves the denial returned rather
	// than blocking on an unanswerable approval.
	resultCtx, resultCancel := context.WithTimeout(ctx, 5*time.Second)
	defer resultCancel()
	result, err := provider.Next(resultCtx.Done())
	if err != nil {
		snapshot, readErr := client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: ref, IncludeTurns: true})
		if readErr != nil {
			t.Fatalf("provider did not resume (%v) and approval state could not be read: %v", err, readErr)
		}
		if len(snapshot.Thread.Evener.PendingEscalations) != 1 {
			t.Fatalf("provider did not resume (%v), but no pending escalation proves the retained relay raised a card: %+v", err, snapshot.Thread.Evener.PendingEscalations)
		}
		t.Fatalf("unwatched curable denial blocked with %d pending approval card(s): %v", len(snapshot.Thread.Evener.PendingEscalations), err)
	}
	if !result.Contains(opening) {
		t.Fatalf("interactive session did not resume after denial: %v", result.Texts())
	}
	result.RespondToolCall("communicate", communicateArgs("denial returned"))
}

func workerTerminalAccepted(turns []appwire.Turn, result string) bool {
	for _, turn := range turns {
		for _, item := range turn.Items {
			if item.Text == result && item.Observation != nil && item.Observation.TerminalAccepted != nil && *item.Observation.TerminalAccepted && item.Observation.EndTurn && item.Observation.EndReason == "done" {
				return true
			}
		}
	}
	return false
}

func managerItemSummary(turns []appwire.Turn) []string {
	var items []string
	for _, turn := range turns {
		for _, item := range turn.Items {
			if item.Type == "systemMessage" {
				continue
			}
			text := item.Text
			if len(text) > 100 {
				text = text[:100]
			}
			items = append(items, turn.Status+":"+item.Type+":"+item.ToolName+":"+text)
		}
	}
	return items
}

func managerWatchNotices(turns []appwire.Turn, watchID string) int {
	count := 0
	for _, turn := range turns {
		for _, item := range turn.Items {
			if item.Type == "steering" && strings.Contains(item.Text, watchID) {
				count++
			}
		}
	}
	return count
}

// Invalid selectors are rejected before the hub creates a worker. The separate
// in-process creation test covers a watch refusal after successful creation.
func TestManagerCreateRejectsInvalidWatchSelectorBeforeCreate(t *testing.T) {
	e2ecap.RequireLoopbackBind(t)
	e2ecap.RequireProcessInspect(t)
	if testing.Short() {
		t.Skip("live-stack e2e: builds binaries and runs a hub + daemons")
	}
	provider, err := fakellm.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(provider.Close)
	stack := startHubStack(t, provider)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	client := stack.dialRPC(ctx, t)
	const task = "EVENER-NOT-SUBMITTED-4D"
	managerRef := startManagerThread(ctx, t, client, stack, "EVENER-MANAGER-WATCH-FAILURE-4D")
	listRoster := func(listCtx context.Context) (map[string]appwire.Thread, error) {
		threads := make(map[string]appwire.Thread)
		cursor := ""
		for {
			page, err := clientRequest[appwire.ThreadListResponse](listCtx, client, appwire.MethodThreadList, appwire.ThreadListParams{Cursor: cursor, Limit: 100})
			if err != nil {
				return nil, err
			}
			for _, thread := range page.Data {
				threads[thread.Evener.Ref] = thread
			}
			if page.NextCursor == "" {
				return threads, nil
			}
			cursor = page.NextCursor
		}
	}
	before, err := listRoster(ctx)
	if err != nil {
		t.Fatal(err)
	}
	manager, managerPresent := before[managerRef]
	if !managerPresent || !manager.Evener.Manager || manager.Evener.InstanceID == "" {
		t.Fatalf("Manager identity missing from initial hub roster: ref=%q roster=%v", managerRef, before)
	}
	// If a regression creates a worker despite rejecting this request, shut it
	// down before the earlier Manager/stack cleanup runs.
	t.Cleanup(func() {
		cleanupCtx, done := context.WithTimeout(context.Background(), 20*time.Second)
		defer done()
		after, err := listRoster(cleanupCtx)
		if err != nil {
			t.Errorf("list hub roster for unexpected-worker cleanup: %v", err)
			return
		}
		for ref := range after {
			if _, existed := before[ref]; existed {
				continue
			}
			if _, err := clientRequest[appwire.EmptyResponse](cleanupCtx, client, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: ref}); err != nil {
				t.Errorf("shutdown unexpected worker %q: %v", ref, err)
			}
		}
	})
	opening, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatal(err)
	}
	opening.RespondToolCall("delegate", map[string]any{
		"prompt": task,
		"hub": map[string]any{
			"cwd": stack.workDir, "model": stack.model,
			"watch": map[string]any{"events": []string{"not-a-watch-event"}},
		},
	})
	call, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatal(err)
	}
	call.RespondToolCall("communicate", communicateArgs("invalid selector handled"))
	awaitThread(ctx, t, client, managerRef, "Manager idle after selector rejection", func(thread appwire.Thread) bool {
		return thread.Status.Type == appwire.ThreadStatusIdle
	})
	turns, err := readTranscriptTurns(ctx, client, managerRef, "full")
	if err != nil {
		t.Fatal(err)
	}
	submittedSelector, rejectedBeforeDispatch := false, false
	for _, turn := range turns {
		for _, item := range turn.Items {
			if item.ToolName != "delegate" {
				continue
			}
			var args struct {
				Prompt string `json:"prompt"`
				Hub    struct {
					CWD   string `json:"cwd"`
					Model string `json:"model"`
					Watch struct {
						Events []string `json:"events"`
					} `json:"watch"`
				} `json:"hub"`
			}
			if err := json.Unmarshal([]byte(item.ArgumentsJSON), &args); err != nil {
				continue
			}
			if args.Prompt != task || args.Hub.CWD != stack.workDir || args.Hub.Model != stack.model || !slices.Equal(args.Hub.Watch.Events, []string{"not-a-watch-event"}) {
				continue
			}
			submittedSelector = true
			if item.PrevalOnly && item.Error != "" {
				rejectedBeforeDispatch = true
			}
		}
	}
	if !submittedSelector || !rejectedBeforeDispatch {
		t.Fatalf("invalid selector was not recorded as a pre-dispatch rejection: submitted=%v rejected=%v turns=%+v", submittedSelector, rejectedBeforeDispatch, turns)
	}
	after, err := listRoster(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Fatalf("hub roster changed after rejected selector: before=%v after=%v", before, after)
	}
	for ref, prior := range before {
		current, ok := after[ref]
		if !ok || current.Evener.InstanceID != prior.Evener.InstanceID {
			t.Fatalf("hub roster identity changed after rejected selector: ref=%q before=%+v after=%+v", ref, prior.Evener, current.Evener)
		}
	}
	if !after[managerRef].Evener.Manager {
		t.Fatalf("Manager role missing after rejected selector: before=%+v after=%+v", manager.Evener, after[managerRef].Evener)
	}
}

func managerToolResult(call *fakellm.Call, out any) bool {
	messages, _ := call.Body["messages"].([]any)
	for _, raw := range slices.Backward(messages) {
		message, _ := raw.(map[string]any)
		if message["role"] != "tool" {
			continue
		}
		body, _ := message["content"].(string)
		return json.Unmarshal([]byte(body), out) == nil
	}
	return false
}

func managerToolRefusal(call *fakellm.Call) string {
	messages, _ := call.Body["messages"].([]any)
	for _, raw := range slices.Backward(messages) {
		message, _ := raw.(map[string]any)
		if message["role"] != "tool" {
			continue
		}
		body, _ := message["content"].(string)
		if json.Valid([]byte(body)) {
			return "latest tool returned JSON without the expected operation"
		}
		return body
	}
	return "no tool result"
}

func TestManagerToolResultRejectsLatestRefusal(t *testing.T) {
	call := &fakellm.Call{Body: map[string]any{"messages": []any{
		map[string]any{"role": "tool", "content": `{"actor":{"kind":"manager"},"read":{}}`},
		map[string]any{"role": "tool", "content": "appwire thread/read: thread subscription is unavailable"},
	}}}
	var response appwire.SessionOperationResponse
	if managerToolResult(call, &response) {
		t.Fatal("parsed a stale successful operation after the current refusal")
	}
	if got := managerToolRefusal(call); got != "appwire thread/read: thread subscription is unavailable" {
		t.Fatalf("latest refusal=%q", got)
	}
}

// The Manager switch must be committed before the first model turn begins.
// Starting with input and toggling afterward races tool-schema construction.
func startManagerThread(ctx context.Context, t *testing.T, client *appwire.Client, stack hubStack, opening string) string {
	t.Helper()
	return startManagerThreadWithSandbox(ctx, t, client, stack, opening, "off")
}

func startManagerThreadWithSandbox(ctx context.Context, t *testing.T, client *appwire.Client, stack hubStack, opening, sandbox string) string {
	t.Helper()
	started, err := clientRequest[appwire.ThreadStartResponse](ctx, client, appwire.MethodThreadStart, appwire.ThreadStartParams{
		Harness: "evener", CWD: stack.workDir, Model: stack.model,
		LaunchOverrides: &appwire.LaunchConfigLayer{Sandbox: sandbox},
		Manager:         true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ref := started.Thread.Evener.Ref
	if ref == "" {
		t.Fatal("empty Manager launch returned no ref")
	}
	t.Cleanup(func() {
		shutdownCtx, done := context.WithTimeout(context.Background(), 20*time.Second)
		defer done()
		shutdown := stack.dialRPC(shutdownCtx, t)
		if _, err := clientRequest[appwire.EmptyResponse](shutdownCtx, shutdown, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: ref}); err != nil {
			t.Errorf("manager shutdown: %v", err)
		}
	})
	if _, err := clientRequest[appwire.TurnStartResponse](ctx, client, appwire.MethodTurnStart, appwire.TurnStartParams{
		Ref: ref, ClientMutationID: newMutationID(t), ExpectedInstanceID: started.Thread.Evener.InstanceID,
		Input: []appwire.InputItem{{Type: "text", Text: opening}},
	}); err != nil {
		t.Fatal(err)
	}
	return ref
}

// Only model responses are scripted. In particular, the typed stop callback must
// be installed by the built CLI, not by this fixture.
func TestE2E_ManagerLocalTypedJobStop(t *testing.T) {
	var cases []concurrentCase
	for _, mode := range []string{"job", "owned_delegate"} {
		cases = append(cases, concurrentCase{name: mode, run: func(t *testing.T) {
			stack, provider := startE2EHubStack(t)
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			client := stack.dialRPC(ctx, t)
			managerRef := startManagerThread(ctx, t, client, stack, "TYPED-STOP-MANAGER")
			manager := typedStopNext(ctx, t, provider)
			started, err := clientRequest[appwire.ThreadStartResponse](ctx, client, appwire.MethodThreadStart, appwire.ThreadStartParams{
				Harness: "evener", CWD: stack.workDir, Model: stack.model,
				LaunchOverrides: &appwire.LaunchConfigLayer{Sandbox: "off"},
				Input:           []appwire.InputItem{{Type: "text", Text: "TYPED-STOP-WORKER"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			workerRef := started.Thread.Evener.Ref
			shutdown := typedStopWorkerShutdown(t, stack, workerRef)
			worker := typedStopNext(ctx, t, provider)
			if !slices.Contains(worker.Texts(), "user: TYPED-STOP-WORKER") {
				t.Fatalf("unexpected worker request: %v", worker.Texts())
			}

			// Both modes stop delegate-owned work inside a live subtree: job
			// mode targets a direct delegate's shell through the session that
			// owns it, owned_delegate mode stops the root's owned subtree with
			// a deeper-owned shell.
			worker.RespondToolCall("delegate", map[string]any{"prompt": "TYPED-STOP-PARENT"})
			parentCall, workerRound := typedStopDelegateRounds(ctx, t, provider, "TYPED-STOP-PARENT")
			parent := typedStopDelegate(ctx, t, client, workerRef, "TYPED-STOP-PARENT")
			shellCaller, jobOwner := parentCall, parent.ChildRef
			var descendant, sibling appwire.SessionDelegate
			if mode == "owned_delegate" {
				parentCall.RespondToolCall("delegate", map[string]any{"prompt": "TYPED-STOP-DESCENDANT"})
				descendantCall, _ := typedStopDelegateRounds(ctx, t, provider, "TYPED-STOP-DESCENDANT")
				descendant = typedStopDelegate(ctx, t, client, workerRef, "TYPED-STOP-DESCENDANT")
				if descendant.ParentDelegateID != parent.DelegateID || parent.Terminal || descendant.Terminal {
					t.Fatalf("invalid live subtree fixture: parent=%+v descendant=%+v", parent, descendant)
				}
				shellCaller, jobOwner = descendantCall, descendant.ChildRef
				workerRound.RespondToolCall("delegate", map[string]any{"prompt": "TYPED-STOP-SIBLING"})
				typedStopDelegateRounds(ctx, t, provider, "TYPED-STOP-SIBLING")
				sibling = typedStopDelegate(ctx, t, client, workerRef, "TYPED-STOP-SIBLING")
				if sibling.ParentDelegateID != "" || sibling.Terminal {
					t.Fatalf("invalid live subtree fixture: sibling=%+v", sibling)
				}
			} else {
				// The worker's open round stays unanswered: the shared
				// provider is FIFO, so a round consumed here would be mistaken
				// for the Manager's result.
				_ = workerRound
			}
			process := typedStopStartShell(ctx, t, provider, shellCaller, shutdown).process
			jobs, err := client.ThreadJobsList(ctx, appwire.SessionActivityListParams{Ref: jobOwner})
			if err != nil || len(jobs.Jobs) != 1 || jobs.Jobs[0].Terminal || jobs.Jobs[0].OwnerRef != jobOwner {
				t.Fatalf("real background shell was not admitted: jobs=%+v err=%v", jobs, err)
			}
			jobID := jobs.Jobs[0].JobID
			// The hub's roster admits a fresh delegate alias asynchronously,
			// and the stop resolves the addressed session through that roster:
			// await the alias with the same activity read the stop uses.
			aliasDeadline := time.Now().Add(30 * time.Second)
			for {
				_, err := clientRequest[appwire.SessionActivitySummary](ctx, client, appwire.MethodEvenerThreadActivityRead, appwire.SessionActivityReadParams{Ref: jobOwner})
				if err == nil {
					break
				}
				if time.Now().After(aliasDeadline) {
					t.Fatalf("descendant alias never became addressable at the local hub: %v", err)
				}
				time.Sleep(200 * time.Millisecond)
			}
			arguments := map[string]any{"maxWaitMs": 10000}
			target := jobID
			if mode == "job" {
				// The job mode addresses the session that owns the shell.
				arguments["ref"] = jobOwner
				arguments["jobId"] = jobID
			} else {
				arguments["ref"] = workerRef
				target = parent.DelegateID
				arguments["delegateId"] = target
			}
			manager.RespondToolCall("job_stop", map[string]any{"hub": map[string]any{"mode": mode, "arguments": arguments}})
			resultRound := typedStopNext(ctx, t, provider)
			var outcome appwire.SessionOperationResponse
			if !managerToolResult(resultRound, &outcome) || outcome.Stop == nil || outcome.Stop.Job == nil || outcome.Stop.Job.JobID != target || outcome.Actor.ManagerRef != managerRef {
				var detail any
				managerToolResult(resultRound, &detail)
				t.Fatalf("bound typed %s stop did not return the target outcome: outcome=%+v detail=%+v refusal=%q", mode, outcome, detail, managerToolRefusal(resultRound))
			}
			if !waitForProcessExit(process, 5*time.Second) {
				t.Fatalf("typed %s stop returned but owned shell PID %d still exists", mode, process.Pid)
			}
			jobStatus := "cancelled"
			if mode == "owned_delegate" {
				jobStatus = "command_killed" // Descendant Close tears down its environment.
			}
			jobs, err = client.ThreadJobsList(ctx, appwire.SessionActivityListParams{Ref: jobOwner})
			if err != nil || len(jobs.Jobs) != 1 || jobs.Jobs[0].JobID != jobID || !jobs.Jobs[0].Terminal || jobs.Jobs[0].Status != jobStatus {
				t.Fatalf("owning job did not settle after %s stop: jobs=%+v err=%v", mode, jobs, err)
			}
			if mode == "owned_delegate" {
				for _, marker := range []string{"TYPED-STOP-PARENT", "TYPED-STOP-DESCENDANT"} {
					row := typedStopDelegate(ctx, t, client, workerRef, marker)
					if !row.Terminal || row.Status != "idle" || row.Outcome != "stopped" || row.Reason != "stopped_by_parent" {
						t.Fatalf("owned subtree member did not stop: %+v", row)
					}
				}
				row := typedStopDelegate(ctx, t, client, workerRef, "TYPED-STOP-SIBLING")
				if row.DelegateID != sibling.DelegateID || row.Terminal || row.Status != "running" {
					t.Fatalf("recursive stop escaped its owned subtree: %+v", row)
				}
			}
			t.Logf("%s target %s settled, shell job %s %s and PID %d gone", mode, target, jobID, jobStatus, process.Pid)
		}})
	}
	runCasesConcurrently(t, cases)
}

// TestE2E_ManagerRemoteDescendantJobStop sends stop through a controller hub to
// a real SSH-hosted hub. A direct delegate of the remote root owns the shell
// job; the Manager addresses that delegate.
func TestE2E_ManagerRemoteDescendantJobStop(t *testing.T) {
	if os.Getenv("EVENER_SSH_E2E") != "1" || os.Getenv("EVENER_SSH_E2E_DEPLOY") != "1" {
		t.Skip("requires EVENER_SSH_E2E=1 EVENER_SSH_E2E_DEPLOY=1 and the disposable localhost SSH fixture")
	}
	e2ecap.RequireLoopbackBind(t)
	e2ecap.RequireProcessInspect(t)
	if testing.Short() {
		t.Skip("live-stack e2e: builds binaries and runs two hubs + daemon")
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
	local, controller, host, hostDir, addr, remoteHost := startManagerAcceptanceSSHFixture(ctx, t, provider)
	managerRef := startManagerThread(ctx, t, controller, local, "REMOTE-STOP-MANAGER")
	managerCall := typedStopNext(ctx, t, provider)
	if !slices.Contains(managerCall.Texts(), "user: REMOTE-STOP-MANAGER") {
		t.Fatalf("unexpected Manager request: %v", managerCall.Texts())
	}
	managerCall.RespondToolCall("model_list", map[string]any{"hub": map[string]any{"host": remoteHost, "refresh": true}})
	managerCall = typedStopNext(ctx, t, provider)
	var modelResult appwire.SessionOperationResponse
	if !managerToolResult(managerCall, &modelResult) || modelResult.Models == nil {
		t.Fatalf("remote model refresh failed: %v", managerCall.Texts())
	}
	selectedModel := ""
	for _, model := range modelResult.Models.Data {
		if model.Provider == "fake" && model.Model == fakellm.ModelID {
			selectedModel = model.Provider + "/" + model.Model
			break
		}
	}
	if selectedModel == "" {
		t.Fatalf("fake model missing from remote catalog: %+v", modelResult.Models.Data)
	}
	token, err := os.ReadFile(hostDir + "/state/auth-token")
	if err != nil {
		t.Fatal(err)
	}
	remoteStack := hubStack{addr: addr, token: strings.TrimSpace(string(token)), workDir: hostDir + "/workspace", home: hostDir + "/home"}
	remoteClient := remoteStack.dialRPC(ctx, t)
	remoteStack.model = selectedModel
	started, err := clientRequest[appwire.ThreadStartResponse](ctx, remoteClient, appwire.MethodThreadStart, appwire.ThreadStartParams{
		Harness: "evener", CWD: remoteStack.workDir, Model: remoteStack.model,
		LaunchOverrides: &appwire.LaunchConfigLayer{Sandbox: "off"},
		Input:           []appwire.InputItem{{Type: "text", Text: "REMOTE-STOP-WORKER"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	workerRef := started.Thread.Evener.Ref
	typedStopWorkerShutdown(t, remoteStack, workerRef)
	worker := typedStopNext(ctx, t, provider)
	if !slices.Contains(worker.Texts(), "user: REMOTE-STOP-WORKER") {
		t.Fatalf("unexpected remote worker request: %v", worker.Texts())
	}
	worker.RespondToolCall("delegate", map[string]any{"prompt": "REMOTE-STOP-PARENT"})
	parentCall, workerRound := typedStopDelegateRounds(ctx, t, provider, "REMOTE-STOP-PARENT")
	parent := typedStopDelegate(ctx, t, remoteClient, workerRef, "REMOTE-STOP-PARENT")
	// Store the PID on the remote host so the test proves remote process settlement.
	pidPath := hostDir + "/workspace/manager-stop.pid"
	parentCall.RespondToolCall("shell", map[string]any{
		"command": fmt.Sprintf("printf '%%s\\n' $$ > %s; exec sleep 300", shellquote.RemoteWord(pidPath)),
		"mode":    "background", "intent": "Starting the owned process for typed stop verification.",
	})
	// Hold the delegate's next model round open, exactly as the local stop
	// fixture holds the owner's: the shared provider is FIFO, so this
	// unconsumed round would otherwise be mistaken for the Manager's result.
	parentContinuation := typedStopNext(ctx, t, provider)
	_ = parentContinuation
	pidBytes, err := host.runStdout("for i in $(seq 1 300); do if test -s " + shellquote.RemoteWord(pidPath) + "; then cat " + shellquote.RemoteWord(pidPath) + "; exit 0; fi; sleep .1; done; exit 1")
	if err != nil {
		t.Fatalf("await remote shell PID: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil || pid < 1 {
		t.Fatalf("invalid remote shell PID %q: %v", pidBytes, err)
	}
	if _, err := host.run("kill -0 " + strconv.Itoa(pid)); err != nil {
		t.Fatalf("admitted remote shell is not alive: pid=%d err=%v", pid, err)
	}
	// The Manager addresses the owning delegate in the remote host's namespace.
	parentID, err := appwire.ParseRef(parent.ChildRef)
	if err != nil {
		t.Fatal(err)
	}
	controllerParentRef := (appwire.Ref{SourceID: remoteHost, ThreadID: parentID.ThreadID}).String()
	jobs, err := remoteClient.ThreadJobsList(ctx, appwire.SessionActivityListParams{Ref: workerRef, Scope: appwire.SessionActivityScopeSubtree})
	var parentJob *appwire.JobActivityJob
	for i := range jobs.Jobs {
		if jobs.Jobs[i].OwnerSessionID == parentID.ThreadID && !jobs.Jobs[i].Terminal {
			parentJob = &jobs.Jobs[i]
			break
		}
	}
	if err != nil || parentJob == nil {
		t.Fatalf("real delegate shell was not admitted: parent=%+v jobs=%+v err=%v", parent, jobs, err)
	}
	// The hosting hub's roster admits a fresh delegate alias asynchronously,
	// and the stop addresses that alias: await it through the same activity
	// read the stop control resolves, so the stop does not race the roster.
	aliasDeadline := time.Now().Add(30 * time.Second)
	for {
		_, err := clientRequest[appwire.SessionActivitySummary](ctx, controller, appwire.MethodEvenerThreadActivityRead, appwire.SessionActivityReadParams{Ref: controllerParentRef})
		if err == nil {
			break
		}
		if time.Now().After(aliasDeadline) {
			t.Fatalf("descendant alias never became addressable at the hosting hub: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
	}
	// workerRound is intentionally held open just like the owner's model round in
	// the local stop fixture; its pending delegate call is not part of this stop.
	_ = workerRound
	managerCall.RespondToolCall("job_stop", map[string]any{"hub": map[string]any{"mode": "job", "arguments": map[string]any{"ref": controllerParentRef, "jobId": parentJob.JobID, "maxWaitMs": 10000}}})
	resultRound := typedStopNext(ctx, t, provider)
	var stopOutcome appwire.SessionOperationResponse
	if !managerToolResult(resultRound, &stopOutcome) || stopOutcome.Stop == nil || stopOutcome.Stop.Job == nil || stopOutcome.Stop.Job.JobID != parentJob.JobID || stopOutcome.Actor.ManagerRef != managerRef {
		var detail any
		managerToolResult(resultRound, &detail)
		t.Fatalf("remote descendant job stop did not return the target outcome: outcome=%+v detail=%+v refusal=%q texts=%q", stopOutcome, detail, managerToolRefusal(resultRound), resultRound.Texts())
	}
	settled, err := host.run("for i in $(seq 1 50); do if ! kill -0 " + strconv.Itoa(pid) + " 2>/dev/null; then exit 0; fi; sleep .1; done; exit 1")
	if err != nil {
		t.Fatalf("remote descendant stop returned but PID %d did not exit: %s", pid, settled)
	}
}

func typedStopNext(ctx context.Context, t *testing.T, provider *fakellm.Server) *fakellm.Call {
	t.Helper()
	call, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatal(err)
	}
	return call
}

func typedStopDelegateRounds(ctx context.Context, t *testing.T, provider *fakellm.Server, prompt string) (child, owner *fakellm.Call) {
	t.Helper()
	for range 2 {
		call := typedStopNext(ctx, t, provider)
		if slices.Contains(call.Texts(), "user: "+prompt) {
			child = call
		} else {
			owner = call
		}
	}
	if child == nil || owner == nil {
		t.Fatalf("delegate and owner rounds missing for %q", prompt)
	}
	return child, owner
}

func typedStopDelegate(ctx context.Context, t *testing.T, client *appwire.Client, ref, task string) appwire.SessionDelegate {
	t.Helper()
	rows, err := client.ThreadDelegatesList(ctx, appwire.SessionActivityListParams{Ref: ref, Scope: appwire.SessionActivityScopeSubtree})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows.Delegates {
		if row.Task == task {
			return row
		}
	}
	t.Fatalf("delegate task %q missing: %+v", task, rows)
	return appwire.SessionDelegate{}
}

type typedStopShell struct {
	pidPath  string
	process  *os.Process
	shutdown func()
}

func typedStopStartShell(ctx context.Context, t *testing.T, provider *fakellm.Server, call *fakellm.Call, shutdown func()) *typedStopShell {
	t.Helper()
	pidPath := filepath.Join(t.TempDir(), "shell.pid")
	shell := &typedStopShell{pidPath: pidPath, shutdown: shutdown}
	// Register before admission. The Session owns cancellation, even if setup
	// fails before we capture the shell PID for the settlement check.
	t.Cleanup(func() { shell.cleanup(t) })
	call.RespondToolCall("shell", map[string]any{
		"command": fmt.Sprintf("printf '%%s\\n' $$ > %s; exec sleep 300", "'"+strings.ReplaceAll(pidPath, "'", "'\"'\"'")+"'"),
		"mode":    "background", "intent": "Starting the owned process for typed stop verification.",
	})
	pid := typedStopAwaitPID(ctx, t, pidPath)
	process, err := os.FindProcess(pid)
	if err != nil || process.Signal(syscall.Signal(0)) != nil {
		t.Fatalf("admitted shell is not alive: pid=%d err=%v", pid, err)
	}
	shell.process = process
	typedStopNext(ctx, t, provider) // Hold the owner's next model round open.
	return shell
}

func (shell *typedStopShell) cleanup(t *testing.T) {
	t.Helper()
	shell.shutdown()
	process := shell.process
	if process == nil {
		// Setup may have failed before capture. Read a completed record only to
		// observe settlement, never to acquire destructive process authority.
		pid, err := typedStopReadPID(shell.pidPath)
		if err != nil {
			t.Errorf("cannot observe shell cleanup: %v", err)
			return
		}
		if pid == 0 {
			t.Error("owned worker shutdown requested, but no complete shell PID was published to prove settlement")
			return
		}
		process, err = os.FindProcess(pid)
		if err != nil {
			t.Errorf("find admitted shell for settlement check: %v", err)
			return
		}
	}
	if !waitForProcessExit(process, 5*time.Second) {
		t.Errorf("owned shell PID %d survived Session shutdown", process.Pid)
	} else {
		t.Logf("owned Session shutdown proved shell PID %d gone", process.Pid)
	}
}

func typedStopWorkerShutdown(t *testing.T, stack hubStack, workerRef string) func() {
	t.Helper()
	shutdown := sync.OnceFunc(func() {
		cleanupCtx, done := context.WithTimeout(context.Background(), 20*time.Second)
		defer done()
		cleanup := stack.dialRPC(cleanupCtx, t)
		if _, err := clientRequest[appwire.EmptyResponse](cleanupCtx, cleanup, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: workerRef}); err != nil {
			t.Errorf("worker shutdown: %v", err)
		}
	})
	t.Cleanup(shutdown)
	return shutdown
}

func typedStopReadPID(path string) (int, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if len(data) == 0 || data[len(data)-1] != '\n' {
		return 0, nil // The publisher has not completed its record yet.
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return 0, fmt.Errorf("invalid published PID %q: %w", data, err)
	}
	if pid <= 0 {
		return 0, fmt.Errorf("invalid published PID %q", data)
	}
	return pid, nil
}

func typedStopAwaitPID(ctx context.Context, t *testing.T, path string) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		pid, err := typedStopReadPID(path)
		if err != nil {
			t.Fatal(err)
		}
		if pid != 0 {
			return pid
		}
		select {
		case <-ctx.Done():
			t.Fatalf("await complete owned shell PID: %v", ctx.Err())
		case <-ticker.C:
		}
	}
}

func TestManagerTypedStopPIDPublication(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shell.pid")
	publisher, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = publisher.Close() })

	// Keep the publisher open at each boundary. These synchronous reads cannot
	// race ahead to the next write or rely on scheduler timing.
	if pid, err := typedStopReadPID(path); pid != 0 || err != nil {
		t.Errorf("created but unwritten PID must remain pending: pid=%d err=%v", pid, err)
	}
	want := os.Getpid()
	if _, err := fmt.Fprint(publisher, want); err != nil {
		t.Fatal(err)
	}
	if pid, err := typedStopReadPID(path); pid != 0 || err != nil {
		t.Errorf("unterminated PID must remain pending: pid=%d err=%v", pid, err)
	}
	if _, err := fmt.Fprintln(publisher); err != nil {
		t.Fatal(err)
	}
	if err := publisher.Close(); err != nil {
		t.Fatal(err)
	}
	if pid, err := typedStopReadPID(path); pid != want || err != nil {
		t.Fatalf("completed PID publication: pid=%d want=%d err=%v", pid, want, err)
	}
}

func TestManagerTypedStopCleanupOwnership(t *testing.T) {
	var cases []concurrentCase
	for _, phase := range []string{"before_pid_capture", "before_manager_stop"} {
		cases = append(cases, concurrentCase{name: phase, run: func(t *testing.T) {
			typedStopCleanupOwnership(t, phase == "before_pid_capture")
		}})
	}
	runCasesConcurrently(t, cases)
}

func typedStopCleanupOwnership(t *testing.T, beforePIDCapture bool) {
	t.Helper()
	stack, provider := startE2EHubStack(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	client := stack.dialRPC(ctx, t)
	started, err := clientRequest[appwire.ThreadStartResponse](ctx, client, appwire.MethodThreadStart, appwire.ThreadStartParams{
		Harness: "evener", CWD: stack.workDir, Model: stack.model,
		LaunchOverrides: &appwire.LaunchConfigLayer{Sandbox: "off"},
		Input:           []appwire.InputItem{{Type: "text", Text: "CLEANUP-OWNERSHIP-WORKER"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	shutdown := typedStopWorkerShutdown(t, stack, started.Thread.Evener.Ref)
	call := typedStopNext(ctx, t, provider)
	shell := typedStopStartShell(ctx, t, provider, call, shutdown)
	admittedProcess := shell.process

	sentinel := exec.Command("sleep", "300")
	if err := sentinel.Start(); err != nil {
		t.Fatal(err)
	}
	sentinelDone := make(chan struct{})
	go func() {
		_ = sentinel.Wait()
		close(sentinelDone)
	}()
	t.Cleanup(func() {
		_ = sentinel.Process.Kill() // This is our exec.Cmd's owned handle, not a reread PID.
		select {
		case <-sentinelDone:
			t.Logf("test-owned sentinel PID %d reaped", sentinel.Process.Pid)
		case <-time.After(5 * time.Second):
			t.Error("test-owned sentinel did not reap")
		}
	})
	if beforePIDCapture {
		// Model a setup failure before the fixture records the process handle.
		// The real Session and its admitted live shell are unchanged.
		shell.process = nil
	} else {
		// A stale announcement must not transfer ownership to another process.
		if err := os.WriteFile(shell.pidPath, fmt.Appendf(nil, "%d\n", sentinel.Process.Pid), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	shell.cleanup(t)
	select {
	case <-sentinelDone:
		t.Fatalf("cleanup killed test-owned sentinel %d: %v", sentinel.Process.Pid, sentinel.ProcessState)
	default:
		if err := sentinel.Process.Signal(syscall.Signal(0)); err != nil {
			t.Fatalf("test-owned sentinel %d is not alive: %v", sentinel.Process.Pid, err)
		}
	}
	if !waitForProcessExit(admittedProcess, 5*time.Second) {
		t.Fatalf("cleanup left the real Session's shell PID %d alive", admittedProcess.Pid)
	}
	t.Logf("cleanup left sentinel PID %d alive and settled owned shell PID %d", sentinel.Process.Pid, admittedProcess.Pid)
}

func TestManagerRosterEmptyInitial(t *testing.T) {
	stack, provider := startE2EHubStack(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	human := stack.dialRPC(ctx, t)
	started, err := clientRequest[appwire.ThreadStartResponse](ctx, human, appwire.MethodThreadStart, appwire.ThreadStartParams{
		Harness: "evener", CWD: stack.workDir, Model: stack.model, Manager: true,
		LaunchOverrides: &appwire.LaunchConfigLayer{Sandbox: "off"},
	})
	if err != nil {
		t.Fatal(err)
	}
	manager := started.Thread
	t.Cleanup(func() {
		shutdownCtx, done := context.WithTimeout(context.Background(), 20*time.Second)
		defer done()
		client := stack.dialRPC(shutdownCtx, t)
		if _, err := clientRequest[appwire.EmptyResponse](shutdownCtx, client, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: manager.Evener.Ref}); err != nil {
			t.Errorf("shutdown Manager: %v", err)
		}
	})
	if _, err := clientRequest[appwire.TurnStartResponse](ctx, human, appwire.MethodTurnStart, appwire.TurnStartParams{
		Ref: manager.Evener.Ref, ExpectedInstanceID: manager.Evener.InstanceID, ClientMutationID: newMutationID(t),
		Input: []appwire.InputItem{{Type: "text", Text: "EMPTY-ROSTER-OPENING"}},
	}); err != nil {
		t.Fatal(err)
	}
	call, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatal(err)
	}
	call.RespondToolCall("job_watch", map[string]any{"operation": "create", "hub": map[string]any{"scope": "top_level"}})
	call, err = provider.Next(ctx.Done())
	if err != nil {
		t.Fatal(err)
	}
	if !call.Contains("roster_initial: true") {
		call.RespondToolCall("communicate", communicateArgs("empty roster armed"))
		call, err = provider.Next(ctx.Done())
		if err != nil {
			t.Fatal(err)
		}
	}
	frames := rosterModelFrames(t, call)
	if !call.Contains("roster_initial: true") || len(frames) != 1 || len(frames[0]) != 0 {
		t.Fatalf("Manager-only initial frames=%+v, want one authoritative empty snapshot", frames)
	}
	call.RespondToolCall("communicate", communicateArgs("empty snapshot received"))
}

// The model is scripted; session creation, questions, watch registration and
// delivered notifications all cross a disposable hub and real daemons.
func TestManagerRosterEndToEnd(t *testing.T) {
	stack, provider := startE2EHubStack(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	human := stack.dialRPC(ctx, t)
	start := func(manager bool) appwire.Thread {
		t.Helper()
		out, err := clientRequest[appwire.ThreadStartResponse](ctx, human, appwire.MethodThreadStart, appwire.ThreadStartParams{
			Harness: "evener", CWD: stack.workDir, Model: stack.model, Manager: manager,
			LaunchOverrides: &appwire.LaunchConfigLayer{Sandbox: "off"},
		})
		if err != nil {
			t.Fatal(err)
		}
		ref := out.Thread.Evener.Ref
		t.Cleanup(func() {
			shutdownCtx, done := context.WithTimeout(context.Background(), 20*time.Second)
			defer done()
			client := stack.dialRPC(shutdownCtx, t)
			if _, err := clientRequest[appwire.EmptyResponse](shutdownCtx, client, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: ref}); err != nil {
				t.Errorf("shutdown %s: %v", ref, err)
			}
		})
		return out.Thread
	}
	first, second := start(false), start(false)
	const opening = "ROSTER-MANAGER-OPENING"
	startTurn := func(thread appwire.Thread, input string) {
		t.Helper()
		if _, err := clientRequest[appwire.TurnStartResponse](ctx, human, appwire.MethodTurnStart, appwire.TurnStartParams{
			Ref: thread.Evener.Ref, ExpectedInstanceID: thread.Evener.InstanceID, ClientMutationID: newMutationID(t),
			Input: []appwire.InputItem{{Type: "text", Text: input}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	ask := func(worker appwire.Thread, marker string) {
		t.Helper()
		startTurn(worker, marker)
		questionCall, err := provider.Next(ctx.Done())
		if err != nil || !questionCall.Contains(marker) {
			t.Fatalf("expected worker model round: %v, call=%v", err, questionCall)
		}
		questionCall.RespondToolCall("ask_user", map[string]any{"questions": []any{map[string]any{
			"question": "Proceed?", "options": []any{map[string]any{"label": "Yes", "description": "Proceed"}, map[string]any{"label": "No", "description": "Wait"}},
		}}})
		awaitThread(ctx, t, human, worker.Evener.Ref, "pending worker question", func(thread appwire.Thread) bool { return thread.Evener.AskPending })
	}
	ask(first, "ROSTER-WORKER-FIRST")
	// A published attention transition is an actual hub tick, so the broker
	// has both workers before the Manager subscribes. No timer guesses when
	// the hub's asynchronous attention worker has caught up.
	attentionPublished := false
	for !attentionPublished {
		select {
		case notice := <-human.Notifications():
			if notice.Method != appwire.NotifyEvenerAttentionChanged {
				continue
			}
			var changed appwire.AttentionChangedPayload
			if err := json.Unmarshal(notice.Params, &changed); err != nil {
				t.Fatal(err)
			}
			for _, entry := range changed.Changed {
				attentionPublished = attentionPublished || entry.Level == "needs_you" && entry.AskPending
			}
		case <-ctx.Done():
			t.Fatal("hub did not publish the worker question before Manager subscribed")
		}
	}
	manager := start(true)
	managerRef := manager.Evener.Ref
	startTurn(manager, opening)
	managerCall := func() *fakellm.Call {
		t.Helper()
		call, err := provider.Next(ctx.Done())
		if err != nil || !call.Contains(opening) {
			readCtx, cancelRead := context.WithTimeout(context.Background(), 5*time.Second)
			read, readErr := clientRequest[appwire.ThreadReadResponse](readCtx, human, appwire.MethodThreadRead, appwire.ThreadReadParams{Ref: managerRef})
			cancelRead()
			if readErr != nil {
				t.Logf("manager read after model-round timeout: %v", readErr)
			} else {
				e := read.Thread.Evener
				t.Logf("manager read after model-round timeout: id=%s session=%s status=%s activeTurn=%q turnCount=%d resumeRequired=%t queueDepth=%d send=%t",
					read.Thread.ID, read.Thread.SessionID, read.Thread.Status.Type, e.ActiveTurnID, e.TurnCount, e.ResumeRequired, e.Queue.Depth, e.Capabilities.Send)
			}
			t.Fatalf("expected Manager model round: %v, call=%v", err, call)
		}
		return call
	}
	call := managerCall()
	call.RespondToolCall("job_watch", map[string]any{"operation": "create", "hub": map[string]any{"scope": "top_level"}})
	call = managerCall()
	watches, err := clientRequest[appwire.SessionWatchesResponse](ctx, human, appwire.MethodEvenerThreadWatchesList, appwire.SessionActivityListParams{Ref: managerRef})
	if err != nil {
		t.Fatal(err)
	}
	watchID, watchCount := "", 0
	for _, row := range watches.Watches {
		if row.State == appwire.SessionWatchStateArmed && row.Watch.Source == "top_level" {
			watchID = row.Watch.ID
			watchCount++
		}
	}
	if watchCount != 1 {
		t.Fatalf("armed aggregate roster watch count=%d, want 1: %+v", watchCount, watches.Watches)
	}
	// The initial notification is delivered to the model, not read out of the
	// Manager's pending journal. It must contain every existing ordinary root.
	initial := call
	if !initial.Contains("roster_initial: true") {
		call.RespondToolCall("communicate", communicateArgs("watch armed"))
		initial = managerCall()
	}
	if !initial.Contains("roster_initial: true") {
		t.Fatal("first delivered roster frame is not marked as a full snapshot")
	}
	initialEntries := rosterModelEntries(t, initial, watchID, managerRef, manager.SessionID)
	if len(initialEntries) != 2 || initialEntries[first.Evener.Ref].Ref != first.Evener.Ref || initialEntries[second.Evener.Ref].Ref != second.Evener.Ref {
		t.Fatalf("initial roster refs=%+v, want both workers", initialEntries)
	}
	if entry := initialEntries[first.Evener.Ref]; entry.Level != "needs_you" || !entry.AskPending {
		t.Fatalf("initial question state=%+v", entry)
	}
	// Keep the Manager's model call open while two meaningful changes queue.
	ask(second, "ROSTER-WORKER-SECOND")
	barrier := start(false)
	initial.RespondToolCall("communicate", communicateArgs("snapshot received"))
	seen := map[string]bool{first.Evener.Ref: true}
	// Drain through the new session's notification to prove both queued
	// changes were delivered, whether merged or in separate frames.
	barrierSeen := false
	for !barrierSeen || len(seen) != 2 {
		wake := managerCall()
		entries := rosterModelEntries(t, wake, watchID, managerRef, manager.SessionID)
		for ref, entry := range entries {
			if ref == barrier.Evener.Ref && entry.Kind == "new" {
				barrierSeen = true
			}
			if (ref == first.Evener.Ref || ref == second.Evener.Ref) && entry.Level == "needs_you" && entry.AskPending {
				seen[ref] = true
			}
		}
		wake.RespondToolCall("communicate", communicateArgs("roster delta received"))
	}
	// Seeing barrier's new entry above proves the daemon already holds its old
	// session in the roster baseline before Clear replaces that session ID.
	awaitThread(ctx, t, human, barrier.Evener.Ref, "worker Clear capability", func(thread appwire.Thread) bool { return thread.Evener.Capabilities.Clear })
	clearedWorker, err := clientRequest[appwire.ThreadClearResponse](ctx, human, appwire.MethodThreadClear, appwire.ThreadClearParams{
		Ref: barrier.Evener.Ref, ExpectedInstanceID: barrier.Evener.InstanceID, ClientMutationID: newMutationID(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	if clearedWorker.Thread.Evener.Ref != barrier.Evener.Ref || clearedWorker.Thread.SessionID == barrier.SessionID {
		t.Fatalf("worker Clear did not retain workspace and replace session: old=%+v new=%+v", barrier, clearedWorker.Thread)
	}
	// A worker Clear is two roster changes on one ref: the retired session
	// disappears, then the replacement appears once its session is live. Each
	// change can open its own Manager turn, and when the two land in one publish
	// the broker merges them. Drain until the replacement's own instance shows
	// up rather than assuming the first turn after the clear already names it;
	// every turn drained here is answered, so no in-flight turn is left behind.
	wantWorker := clearedWorker.Thread.Evener.InstanceID
	for {
		workerClear := managerCall()
		seen := false
		for _, entries := range rosterModelCall(t, workerClear, watchID, managerRef, manager.SessionID) {
			if entry := entries[barrier.Evener.Ref]; entry.Kind == "new" && entry.RosterInstanceID == wantWorker {
				seen = true
			}
		}
		workerClear.RespondToolCall("communicate", communicateArgs("worker Clear received"))
		if seen {
			break
		}
	}
	// Clear retains the workspace ref, but replaces the Manager session ID.
	// The Manager's roster watch stays armed, so a worker's roster change can
	// wake it between the readiness wait below and the clear, and a session
	// with turn work withdraws Clear by design. That wake settles on its own
	// without a model round, so wait for a quiet session again instead of
	// reporting the race as an unavailable clear.
	var cleared appwire.ThreadClearResponse
	for attempt := 0; ; attempt++ {
		awaitThread(ctx, t, human, managerRef, "Manager Clear capability", func(thread appwire.Thread) bool {
			return thread.Evener.Capabilities.Clear && thread.Evener.ActiveTurnID == ""
		})
		cleared, err = clientRequest[appwire.ThreadClearResponse](ctx, human, appwire.MethodThreadClear, appwire.ThreadClearParams{
			Ref: managerRef, ExpectedInstanceID: manager.Evener.InstanceID, ClientMutationID: newMutationID(t),
		})
		if err == nil {
			break
		}
		if attempt == 2 || !threadBusyRefusal(err) {
			t.Fatal(err)
		}
	}
	if cleared.Thread.Evener.Ref != managerRef || cleared.Thread.SessionID == manager.SessionID || !cleared.Thread.Evener.Manager {
		t.Fatalf("Clear did not preserve Manager workspace while replacing session ID: old=%+v new=%+v", manager.Evener, cleared.Thread.Evener)
	}
	// Clear replaces the session behind the stable ref. Wait until the hub
	// resolves the replacement before starting the next turn; a client that
	// sends into the identity transition can otherwise race the roster's view
	// of the new session.
	awaitThread(ctx, t, human, managerRef, "Manager Clear replacement", func(thread appwire.Thread) bool {
		return thread.SessionID == cleared.Thread.SessionID && thread.Evener.ActiveTurnID == "" && thread.Evener.Capabilities.Send
	})
	postClearTurn, err := clientRequest[appwire.TurnStartResponse](ctx, human, appwire.MethodTurnStart, appwire.TurnStartParams{
		Ref: cleared.Thread.Evener.Ref, ExpectedInstanceID: cleared.Thread.Evener.InstanceID, ClientMutationID: newMutationID(t),
		Input: []appwire.InputItem{{Type: "text", Text: opening}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("post-Clear turn start: id=%q status=%q error=%+v receipt=%+v", postClearTurn.Turn.ID, postClearTurn.Turn.Status, postClearTurn.Turn.Error, postClearTurn.Receipt)
	call = managerCall()
	call.RespondToolCall("job_watch", map[string]any{"operation": "create", "hub": map[string]any{"scope": "top_level"}})
	call = managerCall()
	postClear := call
	if !postClear.Contains("roster_initial: true") {
		call.RespondToolCall("communicate", communicateArgs("watch rearmed"))
		postClear = managerCall()
	}
	if !postClear.Contains("roster_initial: true") {
		t.Fatal("post-Clear roster frame is not marked as a fresh snapshot")
	}
	postClearEntries := rosterModelEntries(t, postClear, "", managerRef, cleared.Thread.SessionID)
	if len(postClearEntries) != 3 {
		t.Fatalf("post-Clear snapshot has %d refs, want three workers: %+v", len(postClearEntries), postClearEntries)
	}
	for _, worker := range []appwire.Thread{first, second, barrier} {
		if postClearEntries[worker.Evener.Ref].Ref != worker.Evener.Ref {
			t.Fatalf("post-Clear snapshot missed %s: %+v", worker.Evener.Ref, postClearEntries)
		}
	}
	postClear.RespondToolCall("communicate", communicateArgs("new snapshot received"))
	last := start(false)
	for {
		wake := managerCall()
		entries := rosterModelEntries(t, wake, "", managerRef, cleared.Thread.SessionID)
		wake.RespondToolCall("communicate", communicateArgs("post-Clear delta received"))
		if entries[last.Evener.Ref].Kind == "new" {
			break
		}
	}
}

func rosterModelEntries(t *testing.T, call *fakellm.Call, watchID, managerRef, sessionID string) map[string]appwire.RosterEvent {
	t.Helper()
	frames := rosterModelCall(t, call, watchID, managerRef, sessionID)
	return frames[len(frames)-1]
}

// rosterModelCall returns every roster frame the model call carries, oldest
// first, and holds each frame to the Manager's own contract: the armed watch ID
// rides the round and the Manager never lists itself.
func rosterModelCall(t *testing.T, call *fakellm.Call, watchID, managerRef, sessionID string) []map[string]appwire.RosterEvent {
	t.Helper()
	if watchID != "" && !call.Contains(watchID) {
		t.Fatalf("Manager model round lacks roster watch ID %s", watchID)
	}
	frames := rosterModelFrames(t, call)
	for _, entries := range frames {
		assertRosterExcludesManager(t, entries, managerRef, sessionID)
	}
	return frames
}

func rosterModelFrames(t *testing.T, call *fakellm.Call) []map[string]appwire.RosterEvent {
	t.Helper()
	var frames []map[string]appwire.RosterEvent
	for _, text := range call.Texts() {
		for line := range strings.SplitSeq(text, "\n") {
			const marker = "roster_events: "
			_, payload, found := strings.Cut(line, marker)
			if !found {
				continue
			}
			var events []appwire.RosterEvent
			if err := json.Unmarshal([]byte(payload), &events); err != nil {
				t.Fatalf("decode model-visible roster events: %v", err)
			}
			entries := make(map[string]appwire.RosterEvent, len(events))
			for _, event := range events {
				if event.Ref == "" || entries[event.Ref].Ref != "" {
					t.Fatalf("invalid or duplicate roster ref: %+v", events)
				}
				entries[event.Ref] = event
			}
			frames = append(frames, entries)
		}
	}
	if len(frames) == 0 {
		t.Fatal("Manager model call contains no delivered roster frame")
	}
	return frames
}

func TestRosterModelFramesReplay(t *testing.T) {
	frame := func(ref string) string {
		t.Helper()
		encoded, err := json.Marshal([]appwire.RosterEvent{{Ref: ref, Level: "idle", Kind: "new"}})
		if err != nil {
			t.Fatal(err)
		}
		return "roster_events: " + string(encoded) + "\n"
	}
	call := &fakellm.Call{Body: map[string]any{"messages": []any{
		map[string]any{"role": "user", "content": frame("local:manager") + frame("local:older-worker")},
		map[string]any{"role": "user", "content": frame("local:latest-worker")},
	}}}
	frames := rosterModelFrames(t, call)
	if len(frames) != 3 || frames[0]["local:manager"].Ref == "" || frames[1]["local:older-worker"].Ref == "" || frames[2]["local:latest-worker"].Ref == "" {
		t.Fatalf("replayed roster frames=%+v, want all three in wire order", frames)
	}
}

// threadBusyRefusal reports whether a clear was refused because the session
// still held turn work when the request arrived: the hub's live-read gate says
// the action is unavailable, and the daemon refuses the mutation as a conflict
// naming the unresolved work. Any other refusal is a real failure, not a race.
func threadBusyRefusal(err error) bool {
	var wire appwire.WireError
	if !errors.As(err, &wire) {
		return false
	}
	switch wire.Code {
	case appwire.CodeUnavailable:
		return evenerErrorInfoFromData(wire.Data) == string(appwire.ErrorActionUnavailable)
	case appwire.CodeConflict:
		return strings.Contains(wire.Message, "thread has unresolved ")
	default:
		return false
	}
}

func assertRosterExcludesManager(t *testing.T, entries map[string]appwire.RosterEvent, ref, sessionID string) {
	t.Helper()
	for _, entry := range entries {
		if entry.Ref == ref || entry.Ref == "local:"+sessionID || entry.ID == sessionID {
			t.Fatalf("Manager appears in roster frame: %+v", entry)
		}
	}
}

// The hubs and bearer-authenticated /rpc connections are real. Only the model provider is scripted. The bridge marker denotes an
// honest cooperating hub, not cryptographic proof of a particular peer.
func TestManagerRemotePeerIdentity(t *testing.T) {
	e2ecap.RequireLoopbackBind(t)
	e2ecap.RequireProcessInspect(t)
	if testing.Short() {
		t.Skip("live-stack e2e: builds binaries and runs two hubs + daemon")
	}
	provider, err := fakellm.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(provider.Close)
	hubA, hubB := startHubStack(t, provider), startHubStack(t, provider)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	idA, err := hubcore.NewHubIdentityStore(filepath.Join(hubA.home, "state", "evener", "index.db")).HubID()
	if err != nil {
		t.Fatal(err)
	}
	idB, err := hubcore.NewHubIdentityStore(filepath.Join(hubB.home, "state", "evener", "index.db")).HubID()
	if err != nil || idB == idA {
		t.Fatalf("two persisted hub identities: A=%q B=%q err=%v", idA, idB, err)
	}
	human := hubB.dialRPC(ctx, t)

	// A human cannot assert a peer identity even if it holds the hub token.
	if _, err := human.IdentifySessionToolsPeer(ctx, appwire.SessionToolsPeerParams{HubID: idA}); err == nil {
		t.Fatal("human identity accepted")
	}
	bridge := dialManagerPeerBridge(ctx, t, hubB)
	identified, err := bridge.IdentifySessionToolsPeer(ctx, appwire.SessionToolsPeerParams{HubID: idA})
	if err != nil || identified.HubID != idB {
		t.Fatalf("identify A->B: response=%+v err=%v", identified, err)
	}
	// Repetition on one connection is idempotent, never a new owner selection.
	if repeated, err := bridge.IdentifySessionToolsPeer(ctx, appwire.SessionToolsPeerParams{HubID: idA}); err != nil || repeated != identified {
		t.Fatalf("repeat identify: response=%+v err=%v", repeated, err)
	}
	if _, err := bridge.IdentifySessionToolsPeer(ctx, appwire.SessionToolsPeerParams{HubID: idB}); err == nil {
		t.Fatal("conflicting reidentify accepted")
	}
	fresh := dialManagerPeerBridge(ctx, t, hubB)
	again, err := fresh.IdentifySessionToolsPeer(ctx, appwire.SessionToolsPeerParams{HubID: idA})
	if err != nil || again.HubID != idB {
		t.Fatalf("reconnect identify: response=%+v err=%v", again, err)
	}
	// Neither a human nor an identified peer can change a session's Manager bit.
	for _, client := range []*appwire.Client{human, bridge, fresh} {
		for _, enabled := range []bool{false, true} {
			var response appwire.EmptyResponse
			err := client.Request(ctx, "evener/thread/manager/set", map[string]any{"ref": "local:workspace", "enabled": enabled, "hubId": idA}, &response)
			var wire appwire.WireError
			if !errors.As(err, &wire) || wire.Code != appwire.CodeMethodNotFound {
				t.Fatalf("toggle remains callable: enabled=%t error=%v", enabled, err)
			}
		}
	}

}

func dialManagerPeerBridge(ctx context.Context, t *testing.T, stack hubStack) *appwire.Client {
	t.Helper()
	header := http.Header{}
	header.Set("Authorization", "Bearer "+stack.token)
	header.Set(bridgeOriginHeader, "1")
	transport, err := appwire.DialWebSocketWithHeaders(ctx, "ws://"+stack.addr+"/rpc", nil, header)
	if err != nil {
		t.Fatal(err)
	}
	client := appwire.NewClient(transport)
	t.Cleanup(func() { _ = client.Close() })
	client.Start(context.Background())
	if _, err := client.Initialize(ctx, appwire.InitializeParams{ClientInfo: appwire.ClientInfo{Name: "evener-hub", Version: "test"}}); err != nil {
		t.Fatal(err)
	}
	if !client.Features().SessionTools {
		t.Fatal("peer did not negotiate SessionTools")
	}
	return client
}

func TestE2E_ManagerRemoteSharedInput(t *testing.T) {
	e2ecap.RequireLoopbackBind(t)
	e2ecap.RequireProcessInspect(t)
	if testing.Short() {
		t.Skip("live-stack e2e: builds binaries and runs hub + daemon")
	}
	provider, err := fakellm.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(provider.Close)
	host := startHubStack(t, provider)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	client := host.dialRPC(ctx, t)
	started, err := clientRequest[appwire.ThreadStartResponse](ctx, client, appwire.MethodThreadStart, appwire.ThreadStartParams{
		Harness: "evener", CWD: host.workDir, Model: host.model,
		LaunchOverrides: &appwire.LaunchConfigLayer{Sandbox: "off"},
	})
	if err != nil {
		t.Fatal(err)
	}
	localRef, instance := started.Thread.Evener.Ref, started.Thread.Evener.InstanceID
	t.Cleanup(func() {
		shutdown, done := context.WithTimeout(context.Background(), 20*time.Second)
		defer done()
		if _, err := clientRequest[appwire.EmptyResponse](shutdown, client, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: localRef}); err != nil {
			t.Errorf("remote worker shutdown: %v", err)
		}
	})
	parsed, err := appwire.ParseRef(localRef)
	if err != nil {
		t.Fatal(err)
	}
	ref := appwire.Ref{SourceID: "remote-b", ThreadID: parsed.ThreadID}.String()
	source := appsource.NewRemoteHubSource("remote-b", nil, func(context.Context, string) (*appwire.Client, error) { return client, nil })
	read, err := source.ReadThread(ctx, appwire.ThreadReadParams{Ref: ref})
	if err != nil {
		t.Fatal(err)
	}
	caps := read.Thread.Evener.Capabilities
	wantCaps := appwire.ThreadCapabilities{
		AskFence: true,
		Send:     true, Steer: true, Interrupt: true, Compact: true, Clear: true,
		ForkFromTurn: true, Shutdown: true, ChangeModel: true, ChangeVisionModel: true,
		Queue: true, Goal: true, SharedNotes: true, Rename: true,
		SkillInput: true, CommandInput: true, FileInput: true, StopSubagent: true, WindowRead: true,
	}
	if caps != wantCaps {
		t.Fatalf("shared remote operation qualification: %+v", caps)
	}
	for _, item := range []appwire.InputItem{
		{Type: "skill", Name: "invalid", Text: "skill selections cannot carry text"},
		{Type: "command", Name: "invalid", Text: "command selections cannot carry text"},
		{Type: "unsupported", Text: "not a qualified input mode"},
	} {
		invalid, err := source.StartTurn(ctx, appwire.TurnStartParams{Ref: ref, ExpectedInstanceID: instance, ClientMutationID: newMutationID(t), Input: []appwire.InputItem{item}})
		if err == nil || invalid.Receipt.Disposition == appwire.MutationDispositionApplied {
			t.Fatalf("unsupported or malformed remote input %q was accepted: receipt=%+v err=%v", item.Type, invalid.Receipt, err)
		}
	}
	const opening, steer, queued = "REMOTE-HUMAN-OPENING", "REMOTE-HUMAN-STEER", "REMOTE-HUMAN-QUEUE"
	openingID := newMutationID(t)
	openingRequest := appwire.TurnStartParams{Ref: ref, ExpectedInstanceID: instance, ClientMutationID: openingID, Input: []appwire.InputItem{{Type: "text", Text: opening}}}
	sent, err := source.StartTurn(ctx, openingRequest)
	if err != nil || sent.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("remote Send receipt=%+v err=%v", sent.Receipt, err)
	}
	replay, err := source.StartTurn(ctx, openingRequest)
	if err != nil || replay.Receipt.Disposition != appwire.MutationDispositionReplayed || replay.Receipt.ClientMutationID != openingID {
		t.Fatalf("remote replay ID changed: receipt=%+v err=%v", replay.Receipt, err)
	}
	openingRequest.Input = []appwire.InputItem{{Type: "text", Text: "MUST-NOT-REPLAY-DIFFERENT-INPUT"}}
	if changed, err := source.StartTurn(ctx, openingRequest); err == nil || changed.Receipt.Disposition == appwire.MutationDispositionApplied {
		t.Fatalf("mutation ID was accepted for a different payload: receipt=%+v err=%v", changed.Receipt, err)
	}
	first, err := provider.Next(ctx.Done())
	if err != nil || !first.Contains(opening) {
		t.Fatalf("remote Send did not reach daemon/provider: call=%v err=%v", first, err)
	}
	stale, err := source.QueueTurn(ctx, appwire.TurnQueueParams{Ref: ref, ExpectedInstanceID: "stale-instance", ClientMutationID: newMutationID(t), Input: []appwire.InputItem{{Type: "text", Text: "MUST-NOT-APPEAR"}}})
	if err == nil || stale.Receipt.Disposition == appwire.MutationDispositionApplied {
		t.Fatalf("stale instance admitted input: receipt=%+v err=%v", stale.Receipt, err)
	}
	steered, err := source.SteerTurn(ctx, appwire.TurnSteerParams{Ref: ref, ExpectedInstanceID: instance, ClientMutationID: newMutationID(t), Input: []appwire.InputItem{{Type: "text", Text: steer}}})
	if err != nil || steered.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("remote Steer receipt=%+v err=%v", steered.Receipt, err)
	}
	queuedResult, err := source.QueueTurn(ctx, appwire.TurnQueueParams{Ref: ref, ExpectedInstanceID: instance, ClientMutationID: newMutationID(t), Input: []appwire.InputItem{{Type: "text", Text: queued}}})
	if err != nil || queuedResult.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("remote Queue receipt=%+v err=%v", queuedResult.Receipt, err)
	}
	first.RespondToolCall("read_file", map[string]any{"file_path": host.readableFile})
	second, err := provider.Next(ctx.Done())
	if err != nil || !second.Contains(steer) {
		t.Fatalf("remote Steer did not reach next model round: call=%v err=%v", second, err)
	}
	second.RespondToolCall("communicate", communicateArgs("steering received"))
	third, err := provider.Next(ctx.Done())
	if err != nil || !third.Contains(queued) {
		t.Fatalf("remote Queue did not reach next turn: call=%v err=%v", third, err)
	}
	third.RespondToolCall("communicate", communicateArgs("queue received"))
	turns, err := readTranscriptTurns(ctx, client, localRef, "")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, turn := range turns {
		for _, item := range turn.Items {
			if item.Text == opening || item.Text == steer || item.Text == queued {
				seen[item.Text] = true
				if item.Actor != nil && item.Actor.Kind != "human" {
					t.Fatalf("human remote input actor changed: %+v", item.Actor)
				}
			}
		}
	}
	if !seen[opening] || !seen[steer] || !seen[queued] {
		t.Fatalf("remote history lost input: seen=%v", seen)
	}
}
