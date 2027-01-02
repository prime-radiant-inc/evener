package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/transcriptsearch"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

func TestSubagentRunPreservesStructuredResultAcrossLateNotification(t *testing.T) {
	t.Parallel()
	releaseInitial := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(releaseInitial) }) })
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
		<-releaseInitial
		return communicateWithStructured("original delegate result", map[string]any{
			"message": "original delegate result",
			"summary": "original structured result",
		})
	}, func(llm.Request) llm.Response {
		return communicateWithStructured("late notification handled", map[string]any{
			"message": "late notification handled",
			"summary": "late structured overwrite",
		})
	})
	client := llm.NewClient()
	client.Register(adapter)
	var child *subagent
	parent, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
			subagentAfterFinalStatePublish: func(got *subagent) {
				if got != child {
					t.Errorf("finalization hook child = %p, want %p", got, child)
				}
				enqueueCompletedJobNotification(t, got.sess, "late-structured-job")
			},
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { parent.Close() })

	result := parent.createDelegate(context.Background(), delegateArgs{
		Task: "return structured output before a late notification",
		ResultSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"message": map[string]any{"type": "string"},
				"summary": map[string]any{"type": "string"},
			},
			"required": []string{"message", "summary"},
		},
	})
	if result.Err != nil {
		t.Fatalf("createDelegate: %v", result.Err)
	}
	_, childID, err := transcriptsearch.DecodeRef(result.TranscriptRef)
	if err != nil {
		t.Fatalf("transcriptsearch.DecodeRef(%q): %v", result.TranscriptRef, err)
	}
	child = parent.subagents.get(childID)
	if child == nil {
		t.Fatalf("subagent %s not found", childID)
	}

	lateDriveDone := make(chan error, 1)
	child.sess.SetNotifyFunc(func() {
		_, driveErr := child.sess.ProcessInputKind(context.Background(), "", nil, EntryNotification)
		lateDriveDone <- driveErr
	})
	child.mu.Lock()
	runDone := child.done
	child.mu.Unlock()
	releaseOnce.Do(func() { close(releaseInitial) })

	select {
	case <-runDone:
	case <-time.After(30 * time.Second):
		t.Fatal("stable delegate did not publish its original structured result")
	}
	select {
	case driveErr := <-lateDriveDone:
		if driveErr != nil {
			t.Fatalf("late notification drive: %v", driveErr)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("late notification drive did not finish")
	}
	liveStructured, ok := child.sess.communicateStructured().(map[string]any)
	if !ok || liveStructured["summary"] != "late structured overwrite" {
		t.Fatalf("live child structured result = %#v, want the late notification overwrite", child.sess.communicateStructured())
	}
	packet := loadDelegateTerminalPacket(t, parent, result.DelegateID)
	var structured map[string]any
	err = json.Unmarshal(packet.StructuredResult, &structured)
	if err != nil || structured["summary"] != "original structured result" {
		t.Fatalf("durable stable structured result = %#v (error %v), want original run snapshot", structured, err)
	}
}

func TestSubagentFinalizationRefusesResumeAndDriveUntilCallbackRestored(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		// All three resume/deliver entry points converge on a single code path:
		// delegateRuntime.send (explicit resume, delegate_send, and watch-origin
		// stable send all route through Steer/ReserveStart/CommitStart). There is no
		// distinct entry point to exercise, so the test runs a single case against
		// that shared path rather than three identical copy-pasted iterations.
		fixture := newOwnedJobDrainFixture(t)
		finalizationEntered := make(chan struct{})
		finalizationRelease := make(chan struct{})
		var releaseOnce sync.Once
		t.Cleanup(func() { releaseOnce.Do(func() { close(finalizationRelease) }) })
		var finalizationOnce sync.Once
		updateSessionTestConfig(fixture.child.sess, func(cfg *testConfig) {
			cfg.subagentAfterFinalStatePublish = func(got *subagent) {
				finalizationOnce.Do(func() {
					if got != fixture.child {
						t.Errorf("finalization hook child = %p, want %p", got, fixture.child)
					}
					close(finalizationEntered)
					<-finalizationRelease
				})
			}
		})
		var armOnce sync.Once
		fixture.drainClock.onDrainStop = func() {
			armOnce.Do(func() {
				if err := armOwnedJobDrainAttention(fixture.child.sess, "delegate:finalization-window-job", "finalization-window-job"); err != nil {
					t.Errorf("arm finalization-window attention: %v", err)
				}
			})
		}
		fixture.env.releaseJob()
		select {
		case <-finalizationEntered:
		case <-time.After(30 * time.Second):
			t.Fatal("subagent did not reach the post-publication finalization window")
		}

		fixture.child.mu.Lock()
		running := fixture.child.running
		fixture.child.mu.Unlock()
		if running {
			t.Fatal("finalization hook ran before running=false was published")
		}
		if fixture.parent.driveSubagentNotificationTurn(fixture.child) {
			t.Fatal("automatic notification drive launched during callback restoration")
		}

		// The shared send path (used by explicit resume, delegate_send, and
		// watch-origin stable send) must refuse the message while the finalization
		// callback holds the delegate, returning a retryable target_busy error.
		res := (delegateRuntime{owner: fixture.parent}).send(context.Background(), fixture.result.DelegateID, "resume too early", 0).result
		if !errors.Is(res.Err, errDelegateTargetBusy) {
			t.Fatalf("early send during finalization = %+v, want target_busy", res)
		}
		if queue := fixture.child.sess.SteeringQueueSnapshot(); len(queue) != 0 {
			t.Fatalf("child steering queue during finalization = %+v, want no delivery", queue)
		}
		if requests := fixture.adapter.Requests(); len(requests) != 2 {
			t.Fatalf("provider requests during finalization = %d, want no resumed or automatic turn", len(requests))
		}

		releaseOnce.Do(func() { close(finalizationRelease) })
		// One attention generation presents both the owned shell's completion and
		// the finalization-window attention, and consumes both: no further
		// generation shows the model either again (#3725).
		waitForOwnedJobDrainGeneration(t, fixture.child, fixture.shellHandled, "post-finalization attention generation")
		select {
		case <-fixture.runDone:
		case <-time.After(30 * time.Second):
			t.Fatal("delegate did not finish after callback restoration")
		}
		// The finalize tail re-arms any attention still owed before it closes
		// done, so the re-armed drive's turn (the attention generation above) can
		// still be settling when done fires. A resume sent into that window is
		// refused as target_busy — the send's finalization wait covers only the
		// finalizing refusal, not a drive in flight — so the child must let
		// everything go before the resume is asserted to start.
		requireChildAttentionSettled(t, fixture.child, fixture.adapter.Requests, 3)
		updateSessionTestConfig(fixture.child.sess, func(cfg *testConfig) {
			cfg.subagentAfterFinalStatePublish = nil
		})
		resumed := (delegateRuntime{owner: fixture.parent}).send(context.Background(), fixture.result.DelegateID, "resume after finalization", 0).result
		if resumed.Err != nil || resumed.Action != "started" {
			t.Fatalf("explicit resume after finalization = %+v, want started", resumed)
		}
		fixture.child.mu.Lock()
		resumedDone := fixture.child.done
		fixture.child.mu.Unlock()
		select {
		case <-resumedDone:
		case <-time.After(30 * time.Second):
			t.Fatal("explicit resume after finalization did not finish")
		}
	})
}

func TestSubagentFatalRunStopsOwnedShellAndGatesNotificationDrive(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fatalErr := llm.ErrorFromHTTPStatus("openai", 403, "provider failed after shell launch", nil, nil)
		enteredFatal := make(chan struct{})
		releaseFatal := make(chan struct{})
		var releaseFatalOnce sync.Once
		t.Cleanup(func() { releaseFatalOnce.Do(func() { close(releaseFatal) }) })
		adapter := newFakeErrAdapter("openai", []func(llm.Request) (llm.Response, error){
			func(llm.Request) (llm.Response, error) {
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "fatal-owned-shell",
					Name:      "shell",
					Arguments: json.RawMessage(`{"command":"fatal owned shell","mode":"background"}`),
					Type:      "function",
				}), nil
			},
			func(llm.Request) (llm.Response, error) {
				close(enteredFatal)
				<-releaseFatal
				return llm.Response{}, fatalErr
			},
			func(llm.Request) (llm.Response, error) {
				return agenttest.FinalResponse("explicit resume succeeded"), nil
			},
		})
		client := llm.NewClient()
		client.Register(adapter)
		env := newHeldJobEnvironment(t.TempDir())
		parent, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), env, SessionConfig{
			StateDir:         t.TempDir(),
			MaxSubagentDepth: 1,
			testOnly: testConfig{
				skipGitSnapshot:     true,
				minimalSystemPrompt: true,
				noSyncJobStore:      true,
			},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		t.Cleanup(func() { parent.Close() })
		t.Cleanup(env.releaseJob)

		result := parent.createDelegate(context.Background(), delegateArgs{
			Task: "fail after launching an owned shell",
		})
		if result.Err != nil {
			t.Fatalf("createDelegate: %v", result.Err)
		}
		_, childID, err := transcriptsearch.DecodeRef(result.TranscriptRef)
		if err != nil {
			t.Fatalf("transcriptsearch.DecodeRef(%q): %v", result.TranscriptRef, err)
		}
		child := parent.subagents.get(childID)
		if child == nil {
			t.Fatalf("subagent %s not found", childID)
		}
		select {
		case <-env.started:
		case <-time.After(30 * time.Second):
			t.Fatal("child shell did not start")
		}
		<-enteredFatal
		shellJobID := liveOwnedShellJobID(t, child.sess.jobManager)
		child.mu.Lock()
		childDone := child.done
		child.mu.Unlock()
		releaseFatalOnce.Do(func() { close(releaseFatal) })
		select {
		case <-childDone:
		case <-time.After(30 * time.Second):
			t.Fatal("stable delegate did not finalize after fatal child run")
		}
		select {
		case <-env.signaled:
		case <-time.After(30 * time.Second):
			t.Fatal("fatal child run did not signal its owned shell")
		}

		requests := adapter.Requests()
		if len(requests) != 2 {
			t.Fatalf("provider requests after fatal run = %d, want exactly shell launch and fatal model turn", len(requests))
		}
		child.mu.Lock()
		status := child.status
		childErr := child.err
		fatalRunGated := child.fatalRunGated
		child.mu.Unlock()
		if status != SubagentFailed || !errors.Is(childErr, fatalErr) {
			t.Fatalf("child terminal state = %s, err %v; want failed with original provider error", status, childErr)
		}
		if !fatalRunGated {
			t.Fatal("fatal child run did not retain its automatic-drive gate")
		}
		select {
		case <-childDone:
		default:
			t.Fatal("child done channel remained open after parent delegate finalized")
		}
		rec := loadShellRecord(t, child.sess.jobManager, shellJobID)
		if rec.Status != jobstore.StatusCancelled || rec.Reason != "stopped_by_parent" {
			t.Fatalf("child-owned shell record = status %s reason %q, want cancelled/stopped_by_parent", rec.Status, rec.Reason)
		}
		aggregate := delegateAggregateSnapshot(t, parent.delegateController, result.DelegateID)
		if aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeFailed || aggregate.LatestOutcome.Reason != "run_error" {
			t.Fatalf("stable delegate outcome = %#v, want failed with reason run_error", aggregate.LatestOutcome)
		}
		packet := loadDelegateTerminalPacket(t, parent, result.DelegateID)
		var message string
		if err := json.Unmarshal(packet.Message, &message); err != nil || !strings.Contains(message, fatalErr.Error()) {
			t.Fatalf("stable terminal message = %q (error %v), want original fatal error", message, err)
		}

		if parent.driveSubagentNotificationTurn(child) {
			t.Fatal("fatal-gated child admitted an automatic notification drive")
		}
		if requests := adapter.Requests(); len(requests) != 2 {
			t.Fatalf("provider requests after refused automatic drive = %d, want 2", len(requests))
		}
		// The tail's post-done machinery can still hold the child when done has
		// fired; the resume this asserts is the one that machinery has let go.
		requireChildQuiescent(t, child)
		explicitResume := (delegateRuntime{owner: parent}).send(context.Background(), result.DelegateID, "resume after fatal run", 0).result
		if explicitResume.Err != nil || explicitResume.Action != "started" {
			t.Fatalf("explicit child resume = %+v, want started", explicitResume)
		}
		child.mu.Lock()
		resumedDone := child.done
		child.mu.Unlock()
		select {
		case <-resumedDone:
		case <-time.After(30 * time.Second):
			t.Fatal("explicit child resume did not finish")
		}
		// The resume's request presents the stopped shell's notification and its
		// turn consumes it, so no attention generation follows to show the model
		// that notification again (#3725).
		if requests := adapter.Requests(); len(requests) < 3 || !requestsContain(requests[2:3], shellJobID) {
			t.Fatalf("explicit resume requests = %d, want request 3 to present the stopped shell's notification", len(requests))
		}
		requireChildAttentionSettled(t, child, adapter.Requests, 3)
		child.mu.Lock()
		resumedStatus := child.status
		resumedGate := child.fatalRunGated
		child.mu.Unlock()
		if resumedStatus != SubagentCompleted || resumedGate {
			t.Fatalf("child after explicit resume = status %s fatal gate %v; want completed/false", resumedStatus, resumedGate)
		}
	})
}

func TestIdleFatalGatedWatchSendDropsAndDoesNotPinDrain(t *testing.T) {
	t.Parallel()
	fatalErr := llm.ErrorFromHTTPStatus("openai", 403, "fatal before watch delivery", nil, nil)
	adapter := newFakeErrAdapter("openai", []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, fatalErr
		},
		func(llm.Request) (llm.Response, error) {
			return agenttest.FinalResponse("failed delegate notification handled"), nil
		},
		func(llm.Request) (llm.Response, error) {
			return agenttest.FinalResponse("dropped watch diagnostic handled"), nil
		},
		func(llm.Request) (llm.Response, error) {
			return agenttest.FinalResponse("explicit recovery completed"), nil
		},
	})
	client := llm.NewClient()
	client.Register(adapter)
	parent, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { parent.Close() })

	result := parent.createDelegate(context.Background(), delegateArgs{
		Task: "fail before a persisted watch send",
	})
	if result.Err != nil {
		t.Fatalf("createDelegate: %v", result.Err)
	}
	_, childID, err := transcriptsearch.DecodeRef(result.TranscriptRef)
	if err != nil {
		t.Fatalf("transcriptsearch.DecodeRef(%q): %v", result.TranscriptRef, err)
	}
	child := parent.subagents.get(childID)
	if child == nil {
		t.Fatalf("subagent %s not found", childID)
	}
	child.mu.Lock()
	runDone := child.done
	child.mu.Unlock()
	select {
	case <-runDone:
	case <-time.After(30 * time.Second):
		t.Fatal("stable delegate did not settle its fatal initial run")
	}
	if !child.fatalRunGatedSnapshot() {
		t.Fatalf("retained child %q is not fatal-gated", childID)
	}
	if _, err := parent.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("handle failed delegate notification: %v", err)
	}

	now := parent.jobManager.now()
	for _, event := range restoredWatchSendPendingEvents(parent.ID(), "job_observed", result.DelegateID, now) {
		if err := parent.jobManager.appendEvent(event); err != nil {
			t.Fatalf("append %s: %v", event.Kind, err)
		}
	}
	if err := parent.jobManager.restoreWatchSendPending(); err != nil {
		t.Fatalf("restore persisted watch send: %v", err)
	}
	if pending := loadWatchSendRecord(t, parent.jobManager).Pending; len(pending) != 1 {
		t.Fatalf("persisted watch sends before drain = %+v, want one", pending)
	}

	recheck := make(chan time.Time)
	drainCtx, cancelDrain := context.WithCancel(context.Background())
	t.Cleanup(cancelDrain)
	type drainResult struct {
		output string
		err    error
	}
	drainDone := make(chan drainResult, 1)
	go func() {
		output, err := parent.drainJobTreeWith(drainCtx, recheck, parent.kickDriveTree, parent.ProcessInputKind)
		drainDone <- drainResult{output: output, err: err}
	}()
	select {
	case got := <-drainDone:
		if got.err != nil {
			t.Fatalf("DrainJobTree: %v", got.err)
		}
		requests := adapter.Requests()
		// One notification per turn, in order: request 2 handles the fatal
		// delegate terminal_error, request 3 handles the dropped-watch
		// diagnostic.
		//
		// Each assertion is scoped to the request that handles its notification
		// because requestsContain scans a request's ENTIRE message list, and
		// request 3 carries request 2 as transcript history. An assertion aimed
		// at request 3 is therefore satisfied by anything either turn saw, and
		// cannot tell one coalesced turn from two sequential ones.
		//
		// Scoping watchSeen to request 3 is what carries the ordering. The
		// pending watch send does not exist until after request 2 is already
		// sent, so no assertion ABOUT request 2 can say anything about it.
		fatalSeen := len(requests) == 3 && requestsContain(requests[1:2], "fatal before watch delivery")
		watchSeen := len(requests) == 3 && requestsContain(requests[2:3], "watch send failed")
		if got.output != "dropped watch diagnostic handled" || !watchSeen || !fatalSeen {
			t.Fatalf("DrainJobTree output = %q with %d provider requests (fatal attention in request 2 %t, watch diagnostic in request 3 %t), want one notification per turn in that order", got.output, len(requests), fatalSeen, watchSeen)
		}
	case recheck <- now.Add(time.Second):
		cancelDrain()
		<-drainDone
		t.Fatal("DrainJobTree waited with an idle fatal-gated watch send still pending")
	}
	if parent.jobManager.hasPendingWatchSends() {
		t.Fatal("fatal-gated watch send remained pending after drain")
	}
	if pending := loadWatchSendRecord(t, parent.jobManager).Pending; len(pending) != 0 {
		t.Fatalf("persisted watch sends after drain = %+v, want dropped", pending)
	}
	var dropped bool
	for _, event := range loadJobStoreEvents(t, parent.jobManager) {
		if event.Kind == jobstore.EventWatchSendDropped && event.WatchSend != nil && event.WatchSend.DeliveryID == "delivery_restore_pending" {
			dropped = true
		}
	}
	if !dropped {
		t.Fatal("watch send drop was not persisted")
	}

	recovered := (delegateRuntime{owner: parent}).send(context.Background(), result.DelegateID, "explicitly recover after dropped watch send", 0).result
	if recovered.Err != nil || recovered.Action != "started" {
		t.Fatalf("explicit recovery = %+v, want started", recovered)
	}
	child.mu.Lock()
	recoveredDone := child.done
	child.mu.Unlock()
	select {
	case <-recoveredDone:
	case <-time.After(30 * time.Second):
		t.Fatal("explicit recovery did not finish")
	}
	if child.fatalRunGatedSnapshot() {
		t.Fatal("explicit recovery did not clear fatal gate")
	}
}

func TestSubagentFatalDriveTurnStopsOwnedShellAndSuppressesRedrive(t *testing.T) {
	t.Parallel()
	driveErr := llm.ErrorFromHTTPStatus("openai", 403, "fatal notification turn", nil, nil)
	enteredFatalDrive := make(chan struct{})
	releaseFatalDrive := make(chan struct{})
	var releaseFatalDriveOnce sync.Once
	t.Cleanup(func() { releaseFatalDriveOnce.Do(func() { close(releaseFatalDrive) }) })
	adapter := newFakeErrAdapter("openai", []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			return agenttest.FinalResponse("idle before notification"), nil
		},
		func(llm.Request) (llm.Response, error) {
			return agenttest.ToolCallResponse(llm.ToolCallData{
				ID:        "fatal-drive-shell",
				Name:      "shell",
				Arguments: json.RawMessage(`{"command":"fatal drive shell","mode":"background"}`),
				Type:      "function",
			}), nil
		},
		func(llm.Request) (llm.Response, error) {
			close(enteredFatalDrive)
			<-releaseFatalDrive
			return llm.Response{}, driveErr
		},
	})
	client := llm.NewClient()
	client.Register(adapter)
	env := newHeldJobEnvironment(t.TempDir())
	parent, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), env, SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { parent.Close() })
	t.Cleanup(env.releaseJob)

	result := parent.createDelegate(context.Background(), delegateArgs{
		Task: "idle before a fatal notification turn",
	})
	if result.Err != nil {
		t.Fatalf("createDelegate: %v", result.Err)
	}
	_, childID, err := transcriptsearch.DecodeRef(result.TranscriptRef)
	if err != nil {
		t.Fatalf("transcriptsearch.DecodeRef(%q): %v", result.TranscriptRef, err)
	}
	child := parent.subagents.get(childID)
	if child == nil || child.sess == nil {
		t.Fatalf("subagent %s not found", childID)
	}
	child.mu.Lock()
	initialDone := child.done
	child.mu.Unlock()
	select {
	case <-initialDone:
	case <-time.After(30 * time.Second):
		t.Fatal("stable delegate did not finish before notification drive")
	}
	child.mu.Lock()
	statusBeforeDrive := child.status
	doneBeforeDrive := child.done
	child.mu.Unlock()
	if err := armOwnedJobDrainAttention(child.sess, "delegate:fatal-drive-notification", "fatal-drive-notification"); err != nil {
		t.Fatalf("arm fatal-drive attention: %v", err)
	}
	child.mu.Lock()
	fatalDriveDone := child.done
	child.mu.Unlock()
	if fatalDriveDone == doneBeforeDrive {
		t.Fatal("stable attention did not start a new delegate generation")
	}
	select {
	case <-env.started:
	case <-time.After(30 * time.Second):
		t.Fatal("automatic notification drive did not launch its owned shell")
	}
	<-enteredFatalDrive
	shellJobID := liveOwnedShellJobID(t, child.sess.jobManager)
	shellDone, _ := child.sess.jobManager.jobDone(shellJobID)
	releaseFatalDriveOnce.Do(func() { close(releaseFatalDrive) })
	select {
	case <-env.signaled:
	case <-time.After(30 * time.Second):
		t.Fatal("fatal automatic notification drive did not stop its owned shell")
	}
	select {
	case <-shellDone:
	case <-time.After(30 * time.Second):
		t.Fatal("fatal-drive shell did not durably finalize")
	}
	pending, err := child.sess.pendingDelegateAttentionIDs()
	if err != nil {
		t.Fatalf("read fatal-drive shell attention: %v", err)
	}
	if len(pending) == 0 {
		t.Fatal("fatal-drive shell completion did not retain durable attention")
	}
	select {
	case <-fatalDriveDone:
	case <-time.After(30 * time.Second):
		t.Fatal("fatal attention generation did not finalize")
	}
	child.sess.notify()
	requests := adapter.Requests()
	if len(requests) != 3 {
		t.Fatalf("provider requests after fatal drive = %d, want initial, shell launch, and fatal turns only", len(requests))
	}
	if !child.fatalRunGatedSnapshot() {
		t.Fatal("fatal notification drive did not retain the automatic-drive gate")
	}
	rec := loadShellRecord(t, child.sess.jobManager, shellJobID)
	if rec.Status != jobstore.StatusCancelled || rec.Reason != "stopped_by_parent" {
		t.Fatalf("fatal-drive shell record = status %s reason %q, want cancelled/stopped_by_parent", rec.Status, rec.Reason)
	}
	child.mu.Lock()
	statusAfterDrive := child.status
	resultAfterDrive := child.result
	errAfterDrive := child.err
	doneAfterDrive := child.done
	child.mu.Unlock()
	if statusBeforeDrive != SubagentCompleted || statusAfterDrive != SubagentFailed || !errors.Is(errAfterDrive, driveErr) || doneAfterDrive != fatalDriveDone {
		t.Fatalf("fatal attention generation state = before %s after (%s, %q, %v, %p), want completed -> failed with its exact generation error/done %p",
			statusBeforeDrive, statusAfterDrive, resultAfterDrive, errAfterDrive, doneAfterDrive, fatalDriveDone)
	}
}

func (f *ownedJobDrainFixture) releaseAndWait(t *testing.T) {
	t.Helper()
	f.env.releaseJob()
	select {
	case <-f.runDone:
	case <-time.After(30 * time.Second):
		t.Fatalf("stable delegate %s did not finish after its owned shell exited", f.result.DelegateID)
	}
	waitForOwnedJobDrainGeneration(t, f.child, f.shellHandled, "shell attention generation")
	pending, err := f.child.sess.pendingDelegateAttentionIDs()
	if err != nil {
		t.Fatalf("read pending shell attention after generation: %v", err)
	}
	if len(pending) != 0 {
		waitForOwnedJobDrainGeneration(t, f.child, f.freshHandled, "follow-up attention generation")
	}
}

func armOwnedJobDrainAttention(sess *Session, attentionID, content string) error {
	_, err := sess.appendDelegateNotificationDurably(attentionID, content)
	if err != nil {
		return err
	}
	if err := sess.armDelegateAttention(attentionID); err != nil {
		return err
	}
	return nil
}

func waitForOwnedJobDrainGeneration(t *testing.T, child *subagent, entered <-chan struct{}, description string) {
	t.Helper()
	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		t.Fatalf("%s did not reach the provider", description)
	}
	child.mu.Lock()
	done := child.done
	child.mu.Unlock()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatalf("%s did not finish", description)
	}
}

// parkStableAttentionFinalization holds a finished owned shell right after its
// stable attention arm, before the delivered acknowledgement and its
// running-map delete. The returned wait function blocks until the child has
// executed its first tool after the completion wake (the post-check quiet
// yield); release lets the finalization continue. Cleanup releases the hook so
// a failed assertion cannot wedge the finalizer.
func parkStableAttentionFinalization(ctx context.Context, t *testing.T, child *subagent) (wait, release func()) {
	t.Helper()
	attentionArmed := make(chan struct{})
	releaseParked := make(chan struct{})
	postWakeTool := make(chan struct{})
	var attentionArmedOnce, releaseOnce, postWakeOnce sync.Once
	child.sess.jobManager.testOnlyAfterStableAttentionArm = func(string) {
		attentionArmedOnce.Do(func() {
			close(attentionArmed)
			<-releaseParked
		})
	}
	updateSessionTestConfig(child.sess, func(testCfg *testConfig) {
		testCfg.execToolCheckpoint = func(name string) {
			if name == "after_execute" {
				postWakeOnce.Do(func() { close(postWakeTool) })
			}
		}
	})
	t.Cleanup(func() { releaseOnce.Do(func() { close(releaseParked) }) })
	wait = func() {
		select {
		case <-attentionArmed:
		case <-ctx.Done():
			t.Fatal("finished shell finalization never armed its stable attention")
		}
		select {
		case <-postWakeTool:
		case <-ctx.Done():
			t.Fatal("delegate never ran the post-completion quiet-yield check")
		}
	}
	release = func() { releaseOnce.Do(func() { close(releaseParked) }) }
	return wait, release
}

// requireChildQuiescent waits until every other goroutine in the test's
// synctest bubble is blocked, then asserts child can take a new generation:
// no run, drive or finalizer still holds it. A child that is still settling
// keeps a goroutine runnable, so the wait cannot return before it lets go.
func requireChildQuiescent(t *testing.T, child *subagent) {
	t.Helper()
	synctest.Wait()
	child.mu.Lock()
	blocked := child.startBlockedLocked()
	child.mu.Unlock()
	if blocked {
		t.Fatal("a quiet child still blocks a new generation")
	}
}

// requireChildAttentionSettled waits for the test's synctest bubble to go
// quiet, then asserts child has let every generation go, its transcript holds
// attention, none of it still pending, and the provider saw exactly
// wantRequests requests. With nothing pending, nothing can start another
// generation, so the count is final.
func requireChildAttentionSettled(t *testing.T, child *subagent, requests func() []llm.Request, wantRequests int) {
	t.Helper()
	requireChildQuiescent(t, child)
	// A fresh read: the session's fold cursor belongs to attentionMu.
	fold, err := attentionfold.Read(child.sess.TranscriptPath(), child.sess.id)
	if err != nil {
		t.Fatalf("fold child attention: %v", err)
	}
	if len(fold.Order) == 0 {
		t.Fatal("child transcript holds no attention")
	}
	// The store queue is the authority: every presented item must leave it.
	rows := pendingAttentionRowsForTest(t, child.sess.delegateController, child.sess.owningDelegateID)
	if len(rows) != 0 {
		t.Fatalf("child attention still pending = %#v, want every presented item consumed", rows)
	}
	if got := len(requests()); got != wantRequests {
		t.Fatalf("provider requests = %d, want %d: no generation re-presents consumed attention", got, wantRequests)
	}
}

func (f *ownedJobDrainFixture) requireHandledResult(t *testing.T, wantRequests int, wantResult string) {
	t.Helper()

	requests := f.adapter.Requests()
	if len(requests) != wantRequests {
		t.Fatalf("provider requests = %d, want %d through stable shell attention settlement", len(requests), wantRequests)
	}
	if !requestsContain(requests[2:], "child shell complete") {
		t.Fatalf("final provider request did not contain the shell notification: %+v", requests[2:])
	}

	f.child.mu.Lock()
	result := f.child.result
	status := f.child.status
	f.child.mu.Unlock()
	if status != SubagentCompleted || result != wantResult {
		t.Fatalf("child terminal state = %s, result %q; want completed with result %q", status, result, wantResult)
	}

	stored, _, _, err := f.child.sess.jobManager.readOutput(f.shellJobID, shellInlineOutputBytes)
	if err != nil {
		t.Fatalf("read child-owned shell output: %v", err)
	}
	if !strings.Contains(stored, "child shell complete") {
		t.Fatalf("stored child-owned shell output = %q, want completed shell output", stored)
	}
	rec := loadShellRecord(t, f.child.sess.jobManager, f.shellJobID)
	if rec.Status != jobstore.StatusCompleted {
		t.Fatalf("child-owned shell record = status %s reason %q, want completed", rec.Status, rec.Reason)
	}
	aggregate := delegateAggregateSnapshot(t, f.parent.delegateController, f.result.DelegateID)
	if aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeCompleted {
		t.Fatalf("stable delegate aggregate = %#v, want completed outcome", aggregate)
	}
	packet := loadDelegateTerminalPacket(t, f.parent, f.result.DelegateID)
	var message string
	if err := json.Unmarshal(packet.Message, &message); err != nil {
		t.Fatalf("decode canonical terminal message: %v", err)
	}
	if packet.Kind != delegatestore.PacketReported || strings.TrimSpace(message) != wantResult {
		t.Fatalf("canonical terminal packet = kind %s message %q, want reported result %q", packet.Kind, message, wantResult)
	}
	pending, err := attentionReader.Pending(transcriptPath(f.parent.stateDir, f.parent.id), f.parent.id)
	if err != nil {
		t.Fatalf("read parent stable attention: %v", err)
	}
	if len(pending) != 2 || !strings.HasPrefix(pending[0], "delegate:") || !strings.HasPrefix(pending[1], "delegate:") {
		t.Fatalf("parent pending stable attention = %#v, want the original and attention-generation terminal deliveries", pending)
	}
}

func TestSubagentRunDrainsOwnedShellBeforeFinalizingDelegate(t *testing.T) {
	t.Parallel()
	fixture := newOwnedJobDrainFixture(t)

	fixture.child.mu.Lock()
	running := fixture.child.running
	status := fixture.child.status
	done := fixture.child.done
	fixture.child.mu.Unlock()
	if !running || status != SubagentRunning {
		t.Fatalf("child state while owned shell runs = running %v, status %s; want true/running", running, status)
	}
	ownedShell, _, _ := fixture.child.sess.jobManager.recordForRead(fixture.shellJobID)
	if ownedShell == nil {
		t.Fatalf("child-owned shell %s was finalized before the stable delegate drain", fixture.shellJobID)
	}
	select {
	case <-done:
		t.Fatal("subagent done channel closed while its owned shell was running")
	default:
	}

	fixture.releaseAndWait(t)
	fixture.requireHandledResult(t, 3, "owned shell handled")
}

func TestRetentionDoesNotReclaimSubagentDrainingOwnedWork(t *testing.T) {
	t.Parallel()
	fixture := newOwnedJobDrainFixture(t)

	parent := fixture.parent
	c := parent.delegateController
	terminal := func(id string, endedAt time.Time, acknowledged bool) *subagent {
		t.Helper()
		runtime := newSession(t, withConfig(SessionConfig{}))
		created := delegateControllerCreatedEvent(id, "")
		created.Created.Descriptor.OwnerSessionID = parent.ID()
		created.Created.Descriptor.ChildSessionID = runtime.ID()
		created.Created.Descriptor.TranscriptRef = "local:" + runtime.ID()
		c.mu.Lock()
		_, err := c.appendLocked(created)
		c.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		lease := startHarnessDelegateGeneration(t, c, rootDelegateActor(parent.ID()), id, runtime)
		packet := delegateControllerReportedPacket(id)
		finishDelegateReclaimRuntime(t, c, lease, delegateFinish{
			outcome: delegatestore.OutcomeCompleted, packet: &packet, endedAt: endedAt,
		}, acknowledged, false)
		sub := &subagent{
			id:             runtime.ID(),
			sess:           runtime,
			status:         SubagentCompleted,
			done:           make(chan struct{}),
			resultConsumed: acknowledged,
			endedAt:        &endedAt,
		}
		close(sub.done)
		parent.subagents.track(sub)
		return sub
	}
	ack := terminal("dlg_ack", time.Unix(2, 0).UTC(), true)
	pending := terminal("dlg_pending", time.Unix(1, 0).UTC(), false)
	c.mu.Lock()
	c.maxRetainedTerminal = 2
	c.mu.Unlock()

	if err := parent.reclaimDelegateRuntimeCapacity(1); err != nil {
		t.Fatal(err)
	}
	if c.residentDelegateRuntime("dlg_ack") != nil || parent.subagents.get(ack.id) != nil {
		t.Fatal("acknowledged sibling still resident under retention pressure")
	}
	if c.residentDelegateRuntime("dlg_pending") != pending.sess || parent.subagents.get(pending.id) != pending {
		t.Fatal("older pending sibling reclaimed before acknowledged sibling")
	}
	if c.residentDelegateRuntime(fixture.result.DelegateID) != fixture.child.sess {
		t.Fatal("draining child's runtime was detached")
	}
	if got := fixture.parent.subagents.get(fixture.child.id); got != fixture.child {
		t.Fatalf("draining child %s was reclaimed under retention pressure", fixture.child.id)
	}
	fixture.child.mu.Lock()
	childRunning := fixture.child.running
	childStatus := fixture.child.status
	childClosed := fixture.child.closed
	fixture.child.mu.Unlock()
	if !childRunning || childStatus != SubagentRunning || childClosed {
		t.Fatalf("draining child = running %v, status %s, closed %v; want true/running/false", childRunning, childStatus, childClosed)
	}

	// The shell's attention turn replays pending deliveries for the whole
	// tree. Settle the competing sibling first so only the shell's two
	// generations reach the parent's transcript.
	plans := c.ReplayDeliveries()
	if len(plans) != 1 || plans[0].delegateID != "dlg_pending" {
		t.Fatalf("pending sibling delivery = %+v", plans)
	}
	token, admitted, err := c.BeginDelivery(plans[0])
	if err != nil || !admitted {
		t.Fatalf("pending sibling delivery: admitted=%v err=%v", admitted, err)
	}
	if _, err := c.CompleteDelivery(token, true); err != nil {
		t.Fatal(err)
	}
	fixture.releaseAndWait(t)
	fixture.requireHandledResult(t, 3, "owned shell handled")
}

// TestSubagentFinalizationDrainReenqueueRaceDeterministic reproduces issue #140
// deterministically. The root cause is the non-atomic NotifyPending→NotifyDelivered
// transition in armFinalizedJob: between appending the NotifyPending event and
// persistStableShellAttention marking the record NotifyDelivered, the drain loop's
// rematerializeDurablePendings (run on every 250ms recheck kick) observes the still-
// NotifyPending record and re-enqueues it onto the child's notification queue. The
// drain then sees peekNotifications > 0 and runs a provider turn during finalization
// where none is expected.
//
// The existing TestSubagentFinalizationRefusesResumeAndDriveUntilCallbackRestored
// catches this only intermittently because the race window is scheduler-dependent.
// This test forces the window open with the testOnlyAfterNotifyPendingAppend hook
// (which fires exactly between the NotifyPending append and the NotifyDelivered
// transition) and invokes rematerializeDurablePendings directly, then asserts the
// re-enqueue must NOT happen: the durable pending must not be re-materializable
// while the finalizing job's NotifyDelivered transition is still in flight. Under
// the current (buggy) code rematerializeDurablePendings re-enqueues the record, so
// peekNotifications becomes > 0 and the assertion fails red.
func TestSubagentFinalizationDrainReenqueueRaceDeterministic(t *testing.T) {
	t.Parallel()
	fixture := newOwnedJobDrainFixture(t)

	hookFired := make(chan struct{})
	hookRelease := make(chan struct{})
	var hookReleaseOnce sync.Once
	t.Cleanup(func() { hookReleaseOnce.Do(func() { close(hookRelease) }) })

	// Snapshot captured inside the race window, after rematerializeDurablePendings
	// has been forced to run against the still-NotifyPending record.
	type windowSnapshot struct {
		peekAfterRematerialize int
		requestsAtWindow       int
	}
	windowResult := make(chan windowSnapshot, 1)

	var hookOnce sync.Once
	fixture.child.sess.jobManager.testOnlyAfterNotifyPendingAppend = func(jobID string) {
		hookOnce.Do(func() {
			// We are now inside armFinalizedJob, AFTER the NotifyPending event was
			// appended and the terminal marked notification-pending, but BEFORE
			// persistStableShellAttention transitions the record to NotifyDelivered.
			// This is the exact race window the 250ms drain recheck exploits.
			if jobID != fixture.shellJobID {
				t.Errorf("after-notify-pending hook jobID = %q, want owned shell %q", jobID, fixture.shellJobID)
			}
			// Simulate the drain loop's kick() → rematerializeDurablePendings() that
			// races in during the 250ms recheck window. The queue should be empty here
			// (the stable path does not enqueue on the child's own rail), so the
			// rematerialize path is the one that can strand a re-enqueue.
			childSess := fixture.child.sess
			if err := childSess.rematerializeDurablePendings(); err != nil {
				t.Errorf("rematerializeDurablePendings during finalization window: %v", err)
			}
			peek := childSess.peekNotifications()
			requests := len(fixture.adapter.Requests())
			windowResult <- windowSnapshot{
				peekAfterRematerialize: peek,
				requestsAtWindow:       requests,
			}
			close(hookFired)
			// Hold the window open until the test has inspected the snapshot, so the
			// NotifyDelivered transition cannot race back in and mask the leak.
			<-hookRelease
		})
	}

	// Release the owned shell so it completes and armFinalizedJob enters the window.
	fixture.env.releaseJob()
	select {
	case <-hookFired:
	case <-time.After(30 * time.Second):
		t.Fatal("after-notify-pending hook did not fire during owned shell finalization")
	}

	snap := <-windowResult
	// The invariant the fix must enforce: a job whose NotifyPending→NotifyDelivered
	// transition is in flight must not be re-materializable onto the notification
	// queue. rematerializeDurablePendings must observe the in-flight finalization
	// (or the NotifyDelivered transition must be atomic with the NotifyPending
	// append) and leave the queue empty. Under the buggy code the record is still
	// NotifyPending, so it is re-enqueued and peekNotifications becomes 1.
	if snap.peekAfterRematerialize != 0 {
		t.Fatalf("rematerializeDurablePendings re-enqueued during finalization: peekNotifications = %d, want 0 (NotifyPending→NotifyDelivered transition is non-atomic; issue #140)", snap.peekAfterRematerialize)
	}
	// No provider turn should have fired from the re-enqueue during the window.
	// The two legitimate requests are the shell launch and the idle report; the
	// re-enqueued pending would drive a third (the CI count=3 failure).
	if snap.requestsAtWindow != 2 {
		t.Fatalf("provider requests at finalization window = %d, want 2 (shell launch + idle); a third means the re-enqueue drove a turn", snap.requestsAtWindow)
	}

	// Release armFinalizedJob and let finalization complete normally.
	hookReleaseOnce.Do(func() { close(hookRelease) })
	fixture.releaseAndWait(t)
	fixture.requireHandledResult(t, 3, "owned shell handled")
}

// TestSubagentFinalizationRematerializeLoadSnapshotStraddle pins the discipline
// documented on outstandingDrainJobIDs: the durable snapshot and the running-map
// read that rematerializeDurablePendings bases its re-enqueue decision on must be
// taken under the SAME jm.mu hold. A pass that loads the durable records first
// and snapshots the run registry afterwards can straddle a finalization: the load
// observes the still-NotifyPending record, armFinalizedJob then appends
// NotifyDelivered and deletes the run, and the late snapshot no longer shows the
// job as live — so the stale pending is re-enqueued after its delivery, driving
// the same extra finalization provider turn as issue #140 through a narrower
// window. The test parks armFinalizedJob in its notify-pending window, parks a
// rematerialize pass on its already-loaded durable snapshot, lets finalization
// complete, releases the pass, and asserts nothing was re-enqueued.
func TestSubagentFinalizationRematerializeLoadSnapshotStraddle(t *testing.T) {
	t.Parallel()
	fixture := newOwnedJobDrainFixture(t)
	childSess := fixture.child.sess
	jm := childSess.jobManager

	windowOpen := make(chan struct{})
	windowRelease := make(chan struct{})
	var windowReleaseOnce sync.Once
	t.Cleanup(func() { windowReleaseOnce.Do(func() { close(windowRelease) }) })
	var windowOnce sync.Once
	jm.testOnlyAfterNotifyPendingAppend = func(string) {
		windowOnce.Do(func() {
			close(windowOpen)
			<-windowRelease
		})
	}

	loaded := make(chan struct{})
	loadRelease := make(chan struct{})
	var loadReleaseOnce sync.Once
	t.Cleanup(func() { loadReleaseOnce.Do(func() { close(loadRelease) }) })
	var loadOnce sync.Once

	// Complete the owned shell; armFinalizedJob parks with the record durably
	// NotifyPending and the run still in the run registry.
	fixture.env.releaseJob()
	select {
	case <-windowOpen:
	case <-time.After(30 * time.Second):
		t.Fatal("after-notify-pending hook did not fire during owned shell finalization")
	}

	jm.mu.Lock()
	jm.testOnlyAfterRematerializeDurableLoad = func() {
		loadOnce.Do(func() {
			close(loaded)
			<-loadRelease
		})
	}
	jm.mu.Unlock()

	// Start a rematerialize pass and park it on its already-loaded durable
	// snapshot, which still shows the shell record NotifyPending.
	remDone := make(chan error, 1)
	go func() { remDone <- childSess.rematerializeDurablePendings() }()
	select {
	case <-loaded:
	case <-time.After(30 * time.Second):
		t.Fatal("rematerialize pass did not reach its durable-load hook")
	}

	// Let finalization run to completion: NotifyDelivered is appended and the run
	// leaves the run registry while the rematerialize pass is still parked.
	windowReleaseOnce.Do(func() { close(windowRelease) })
	waitForOwnedShellFinalized(t, jm, fixture.shellJobID)

	// Release the parked pass. Its durable snapshot is stale (NotifyPending), so
	// only a running-map view taken under the same jm.mu hold as the load can
	// tell it armFinalizedJob owned — and has since delivered — that notification.
	loadReleaseOnce.Do(func() { close(loadRelease) })
	select {
	case err := <-remDone:
		if err != nil {
			t.Fatalf("rematerializeDurablePendings: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("rematerialize pass did not finish")
	}
	if n := childSess.peekNotifications(); n != 0 {
		t.Fatalf("straddling rematerialize re-enqueued a delivered notification: peekNotifications = %d, want 0", n)
	}

	// The delivered notification must reach the child exactly once, via the
	// stable-attention drive: three provider turns total, ending on the owned
	// shell result. A duplicate child-rail delivery would add a fourth turn and
	// leave the child on the fresh-notification response instead.
	fixture.releaseAndWait(t)
	fixture.requireHandledResult(t, 3, "owned shell handled")
}

// waitForOwnedShellFinalized waits until armFinalizedJob has finished the owned
// shell's finalization: the run has left the run registry (which happens strictly
// after the stable path appends NotifyDelivered) and the durable record reads
// NotifyDelivered.
func waitForOwnedShellFinalized(t *testing.T, jm *jobManager, jobID string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		run, _, _ := jm.recordForRead(jobID)
		live := run != nil
		if !live {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("owned shell %s did not leave the run registry after its finalization window was released", jobID)
		}
		time.Sleep(2 * time.Millisecond)
	}
	rec, err := jm.loadStoredJob(jobID)
	if err != nil {
		t.Fatalf("load job store after finalization: %v", err)
	}
	if rec == nil || rec.NotifyState != jobstore.NotifyDelivered {
		t.Fatalf("owned shell %s record = %+v, want NotifyDelivered after finalization", jobID, rec)
	}
}

// quietHubTestSession builds a Session on the given fake clock that is able to
// receive quiet attention: a real transcript writer plus a controller whose
// root runtime is the session itself.
func quietHubTestSession(t *testing.T, clk *agenttest.FakeClock) (*Session, *delegateTreeController) {
	t.Helper()
	root := newDelegateAttentionTestSession(t)
	root.clock = clk
	controller, _ := newDelegateControllerTestHarness(t, 2, 2)
	controller.rootRuntime = root
	root.delegateController = controller
	return root, controller
}

func seedQuietHubLease(t *testing.T, controller *delegateTreeController, clk *agenttest.FakeClock, id string) delegateLease {
	t.Helper()
	seedDelegateControllerRunning(t, controller, id, "")
	child := &Session{clock: clk, delegateController: controller}
	controller.live[id].bindFixtureRuntime(child)
	controller.live[id].activityAt = clk.Now()
	return delegateLease{delegateID: id, generation: 1}
}

// wedgeQuietLease marks lease's in-flight slot busy so the hub coalesces
// (drops) its ticks, as it does while a real tick is blocked on durable I/O.
// Call it before any clock advance so no tick races the swap. The returned
// func frees the slot.
func wedgeQuietLease(t *testing.T, s *Session, lease delegateLease) (unwedge func()) {
	t.Helper()
	s.quietWatch.mu.Lock()
	var busy *uint32
	if hub := s.quietWatch.hub; hub != nil {
		for entry := range hub.entries {
			if entry.lease == lease {
				busy = entry.busy
			}
		}
	}
	s.quietWatch.mu.Unlock()
	if busy == nil {
		t.Fatal("lease has no in-flight guard")
	}
	if !atomic.CompareAndSwapUint32(busy, 0, 1) {
		t.Fatal("lease already has a tick in flight")
	}
	return func() { atomic.StoreUint32(busy, 0) }
}

// quietHubTripwire bounds waits on real completion signals: the entry channel
// (closed by detach), the tick hook (fired by tick work), and the hub exit
// channel (closed when the serve loop returns). Detach, tick work, and hub
// shutdown are all in-process with no I/O, so this fires only on a genuine
// hang, never on scheduler contention. It is a tripwire only — the
// synchronization mechanism is the channel, not time
// (docs/developing-evener/testing.md Flakes and Timeouts).
const quietHubTripwire = 10 * time.Second

// armQuietTicks installs the tick-done hook for exactly the leases in want and
// returns the wait for their completions. Call it BEFORE advancing the fake
// clock: Advance delivers the buffered tick to the hub loop, which can consume
// it and finish the tick work before a hook installed after Advance exists,
// flaking the wait on the 10s tripwire. The hook fires on the tick worker
// after the durable write lands, so a received signal means the attention is
// already readable (each lease fires once per shared tick). The returned wait
// collects the leases in arrival order.
func armQuietTicks(t *testing.T, root *Session, want map[delegateLease]int) func() []delegateLease {
	t.Helper()
	ticks := make(chan delegateLease, 16)
	root.cfg.testOnly.delegateQuietWatchTickDone = func(lease delegateLease) { ticks <- lease }
	remaining := make(map[delegateLease]int, len(want))
	maps.Copy(remaining, want)
	left := 0
	for _, n := range want {
		left += n
	}
	var got []delegateLease
	return func() []delegateLease {
		t.Helper()
		timer := time.NewTimer(quietHubTripwire)
		defer timer.Stop()
		for left > 0 {
			select {
			case lease := <-ticks:
				if remaining[lease] <= 0 {
					t.Fatalf("unexpected tick for lease %+v (got so far %+v)", lease, got)
				}
				remaining[lease]--
				left--
				got = append(got, lease)
			case <-timer.C:
				t.Fatalf("timed out waiting for %d more tick(s), got %+v", left, got)
			}
		}
		return got
	}
}

// ageHubLeasesPastQuietWindow moves virtual time past the quiet window BEFORE
// any watchdog is armed, so the tests below fire exactly one shared tick into
// an empty ticker buffer. Advancing while the hub ticker is armed would fire
// ~20 ticks into the size-1 buffer: all but the first (a pre-window no-op)
// drop, and waiting for the hub loop to consume the stale tick without
// stealing it from the loop's own channel is inherently racy. Lease
// eligibility timing is orthogonal here (covered by the supervision tests);
// these tests cover hub fan-out, detach, coalescing, and shutdown.
func ageHubLeasesPastQuietWindow(clk *agenttest.FakeClock) {
	clk.Advance(delegateQuietWindow)
}

func TestDelegateQuietHub_SharedTicksReachAllLeases(t *testing.T) {
	clk := agenttest.NewFakeClockAt(time.Date(2026, 8, 14, 9, 0, 0, 0, time.UTC))
	root, controller := quietHubTestSession(t, clk)
	leaseA := seedQuietHubLease(t, controller, clk, "dlg_hub_a")
	leaseB := seedQuietHubLease(t, controller, clk, "dlg_hub_b")
	ageHubLeasesPastQuietWindow(clk)

	cancelA := root.startDelegateQuietWatchdog(context.Background(), leaseA)
	defer cancelA()
	cancelB := root.startDelegateQuietWatchdog(context.Background(), leaseB)
	defer cancelB()

	if got := clk.BlockedCount(); got != 1 {
		t.Fatalf("quiet hub tickers = %d, want 1 shared ticker", got)
	}

	want := map[delegateLease]int{leaseA: 1, leaseB: 1}
	wait := armQuietTicks(t, root, want)
	clk.Advance(delegateQuietCheckInterval)
	if got := wait(); len(got) != 2 {
		t.Fatalf("shared-tick completions = %+v, want one per lease", got)
	}
	if got := pendingQuietAttention(t, root); len(got) != 2 {
		t.Fatalf("shared-tick quiet attention = %#v, want one per lease", got)
	}
}

func TestDelegateQuietHub_DetachedLeaseStopsReceiving(t *testing.T) {
	clk := agenttest.NewFakeClockAt(time.Date(2026, 8, 14, 9, 0, 0, 0, time.UTC))
	root, controller := quietHubTestSession(t, clk)
	leaseA := seedQuietHubLease(t, controller, clk, "dlg_hub_a")
	leaseB := seedQuietHubLease(t, controller, clk, "dlg_hub_b")
	ageHubLeasesPastQuietWindow(clk)

	cancelA := root.startDelegateQuietWatchdog(context.Background(), leaseA)
	cancelB := root.startDelegateQuietWatchdog(context.Background(), leaseB)
	defer cancelB()

	// Detach is synchronous: cancelA has stopped lease A's ticks before it
	// returns, so the tick below reaches only lease B.
	cancelA()
	if got := clk.BlockedCount(); got != 1 {
		t.Fatalf("quiet hub tickers after one of two leases detached = %d, want the shared ticker still running", got)
	}

	wait := armQuietTicks(t, root, map[delegateLease]int{leaseB: 1})
	clk.Advance(delegateQuietCheckInterval)
	if got := wait(); len(got) != 1 || got[0] != leaseB {
		t.Fatalf("remaining lease ticks = %+v, want [%+v]", got, leaseB)
	}
	got := pendingQuietAttention(t, root)
	for _, id := range got {
		if id == delegateQuietAttentionID(leaseA) {
			t.Fatalf("detached lease still ticked: %#v", got)
		}
	}
	if len(got) != 1 || got[0] != delegateQuietAttentionID(leaseB) {
		t.Fatalf("remaining lease attention = %#v, want [%q]", got, delegateQuietAttentionID(leaseB))
	}
}

func TestDelegateQuietHub_StopsAfterLastDetach(t *testing.T) {
	clk := agenttest.NewFakeClockAt(time.Date(2026, 8, 14, 9, 0, 0, 0, time.UTC))
	root, controller := quietHubTestSession(t, clk)
	lease := seedQuietHubLease(t, controller, clk, "dlg_hub_last")

	cancel := root.startDelegateQuietWatchdog(context.Background(), lease)
	if got := clk.BlockedCount(); got != 1 {
		t.Fatalf("quiet hub tickers = %d, want 1", got)
	}
	cancel()

	// Detach stops the ticker synchronously.
	if got := clk.BlockedCount(); got != 0 {
		t.Fatalf("quiet hub tickers after last detach = %d, want 0 (ticker stopped)", got)
	}
}

func TestDelegateQuietHub_ParentCancelStopsTicker(t *testing.T) {
	clk := agenttest.NewFakeClockAt(time.Date(2026, 8, 14, 9, 0, 0, 0, time.UTC))
	root, controller := quietHubTestSession(t, clk)
	lease := seedQuietHubLease(t, controller, clk, "dlg_hub_parent")
	ageHubLeasesPastQuietWindow(clk)

	parent, cancelParent := context.WithCancel(context.Background())
	stop := root.startDelegateQuietWatchdog(parent, lease)
	defer stop()
	if got := clk.BlockedCount(); got != 1 {
		t.Fatalf("quiet hub tickers = %d, want 1", got)
	}

	// Cancelling the parent runs detach on the AfterFunc goroutine; the
	// returned CancelFunc joins it (detach is sync.Once-guarded and closes its
	// stopped channel), so everything below is a direct assertion, not a poll.
	cancelParent()
	stop()

	if got := clk.BlockedCount(); got != 0 {
		t.Fatalf("quiet hub tickers after parent cancel = %d, want 0 (ticker stopped)", got)
	}
}

func TestDelegateQuietHub_RearmAfterLastDetachFiresNewTicker(t *testing.T) {
	clk := agenttest.NewFakeClockAt(time.Date(2026, 8, 14, 9, 0, 0, 0, time.UTC))
	root, controller := quietHubTestSession(t, clk)
	leaseFirst := seedQuietHubLease(t, controller, clk, "dlg_hub_rearm_first")
	leaseSecond := seedQuietHubLease(t, controller, clk, "dlg_hub_rearm_second")
	ageHubLeasesPastQuietWindow(clk)

	cancelFirst := root.startDelegateQuietWatchdog(context.Background(), leaseFirst)
	defer cancelFirst()
	cancelFirst()

	if got := clk.BlockedCount(); got != 0 {
		t.Fatalf("quiet hub tickers after last detach = %d, want 0 (ticker stopped)", got)
	}

	// Re-arming the same session after the last detach must build a fresh
	// ticker that delivers: the old one is stopped and its loop has exited.
	cancelSecond := root.startDelegateQuietWatchdog(context.Background(), leaseSecond)
	defer cancelSecond()
	if got := clk.BlockedCount(); got != 1 {
		t.Fatalf("quiet hub tickers after re-arm = %d, want 1 shared ticker", got)
	}

	wait := armQuietTicks(t, root, map[delegateLease]int{leaseSecond: 1})
	clk.Advance(delegateQuietCheckInterval)
	if got := wait(); len(got) != 1 || got[0] != leaseSecond {
		t.Fatalf("re-armed lease ticks = %+v, want [%+v]", got, leaseSecond)
	}
	if got := pendingQuietAttention(t, root); len(got) != 1 || got[0] != delegateQuietAttentionID(leaseSecond) {
		t.Fatalf("re-armed lease attention = %#v, want [%q]", got, delegateQuietAttentionID(leaseSecond))
	}
}

func TestDelegateQuietHub_BlockedLeaseDelaysNeitherOthersNorShutdown(t *testing.T) {
	clk := agenttest.NewFakeClockAt(time.Date(2026, 8, 14, 9, 0, 0, 0, time.UTC))
	root, controller := quietHubTestSession(t, clk)
	leaseSlow := seedQuietHubLease(t, controller, clk, "dlg_hub_slow")
	leaseFast := seedQuietHubLease(t, controller, clk, "dlg_hub_fast")
	ageHubLeasesPastQuietWindow(clk)

	cancelSlow := root.startDelegateQuietWatchdog(context.Background(), leaseSlow)
	defer cancelSlow()
	cancelFast := root.startDelegateQuietWatchdog(context.Background(), leaseFast)
	defer cancelFast()

	// Wedge the slow lease's in-flight slot so the hub coalesces (drops) its
	// ticks instead of queueing a goroutine per tick.
	defer wedgeQuietLease(t, root, leaseSlow)()

	wait := armQuietTicks(t, root, map[delegateLease]int{leaseFast: 1})
	clk.Advance(delegateQuietCheckInterval)
	if got := wait(); len(got) != 1 || got[0] != leaseFast {
		t.Fatalf("ticks with blocked lease = %+v, want only [%+v]", got, leaseFast)
	}
	if got := pendingQuietAttention(t, root); len(got) != 1 || got[0] != delegateQuietAttentionID(leaseFast) {
		t.Fatalf("attention with blocked lease = %#v, want only %q", got, delegateQuietAttentionID(leaseFast))
	}

	// Shutdown must not wait for the wedged tick: detach is synchronous and
	// never joins tick work, so both cancels return directly. The tripwire
	// below guards the join only against a genuine hang.
	shutdown := make(chan struct{})
	go func() {
		defer close(shutdown)
		cancelSlow()
		cancelFast()
	}()
	select {
	case <-shutdown:
	case <-time.After(quietHubTripwire):
		t.Fatal("hub shutdown blocked on wedged lease tick")
	}
}

// Attaches racing the last detach on one session must never strand a lease on
// a dead ticker: each worker churns attach/detach and then leaves its final
// registration attached, so every worker's lease must still tick afterwards.
func TestDelegateQuietHub_ConcurrentAttachDetachNeverStrandsALease(t *testing.T) {
	const workers, rounds = 8, 40
	clk := agenttest.NewFakeClockAt(time.Date(2026, 8, 14, 9, 0, 0, 0, time.UTC))
	root, controller := quietHubTestSession(t, clk)
	leases := make([]delegateLease, workers)
	for i := range leases {
		leases[i] = seedQuietHubLease(t, controller, clk, fmt.Sprintf("dlg_hub_churn_%d", i))
	}
	ageHubLeasesPastQuietWindow(clk)

	cancels := make([]context.CancelFunc, workers)
	var wg sync.WaitGroup
	for i, lease := range leases {
		wg.Go(func() {
			for range rounds {
				root.startDelegateQuietWatchdog(context.Background(), lease)()
			}
			cancels[i] = root.startDelegateQuietWatchdog(context.Background(), lease)
		})
	}
	wg.Wait()
	t.Cleanup(func() {
		for _, cancel := range cancels {
			cancel()
		}
	})
	if got := clk.BlockedCount(); got != 1 {
		t.Fatalf("quiet hub tickers with %d leases attached = %d, want 1 shared ticker", workers, got)
	}

	want := make(map[delegateLease]int, workers)
	for _, lease := range leases {
		want[lease] = 1
	}
	wait := armQuietTicks(t, root, want)
	clk.Advance(delegateQuietCheckInterval)
	if got := wait(); len(got) != workers {
		t.Fatalf("ticks after churn = %+v, want one per attached lease", got)
	}

	for _, cancel := range cancels {
		cancel()
	}
	if got := clk.BlockedCount(); got != 0 {
		t.Fatalf("quiet hub tickers after all leases detached = %d, want 0", got)
	}
}

// A lease that stays attached keeps its ticker through other leases churning
// on the same session.
func TestDelegateQuietHub_ChurnLeavesAttachedLeaseTicking(t *testing.T) {
	const workers, rounds = 8, 40
	clk := agenttest.NewFakeClockAt(time.Date(2026, 8, 14, 9, 0, 0, 0, time.UTC))
	root, controller := quietHubTestSession(t, clk)
	churn := make([]delegateLease, workers)
	for i := range churn {
		churn[i] = seedQuietHubLease(t, controller, clk, fmt.Sprintf("dlg_hub_churn_%d", i))
	}
	anchor := seedQuietHubLease(t, controller, clk, "dlg_hub_anchor")
	ageHubLeasesPastQuietWindow(clk)

	cancelAnchor := root.startDelegateQuietWatchdog(context.Background(), anchor)
	defer cancelAnchor()
	var wg sync.WaitGroup
	for _, lease := range churn {
		wg.Go(func() {
			for range rounds {
				cancel := root.startDelegateQuietWatchdog(context.Background(), lease)
				cancel()
			}
		})
	}
	wg.Wait()
	if got := clk.BlockedCount(); got != 1 {
		t.Fatalf("quiet hub tickers with one lease attached = %d, want 1", got)
	}
	wait := armQuietTicks(t, root, map[delegateLease]int{anchor: 1})
	clk.Advance(delegateQuietCheckInterval)
	if got := wait(); len(got) != 1 || got[0] != anchor {
		t.Fatalf("ticks after churn = %+v, want [%+v]", got, anchor)
	}
}

// A quiet attention witness identifies one delegate generation and stretch
// sequence.
func TestDelegateQuietAttentionID(t *testing.T) {
	t.Parallel()
	lease := delegateLease{delegateID: "dlg_123", generation: 2}
	got := delegateQuietAttentionID(lease)
	want := "quiet:dlg_123:2:1"
	if got != want {
		t.Fatalf("delegateQuietAttentionID = %q, want %q", got, want)
	}
}

func TestDelegateQuietAttentionIDForStretch(t *testing.T) {
	t.Parallel()
	lease := delegateLease{delegateID: "dlg_abc", generation: 5}
	tests := []struct {
		seq  uint64
		want string
	}{
		{0, "quiet:dlg_abc:5:0"},
		{1, "quiet:dlg_abc:5:1"},
		{99, "quiet:dlg_abc:5:99"},
	}
	for _, tc := range tests {
		if got := delegateQuietAttentionIDForStretch(lease, tc.seq); got != tc.want {
			t.Errorf("stretch(%d) = %q, want %q", tc.seq, got, tc.want)
		}
	}
}

func TestDelegateQuietAttentionContent(t *testing.T) {
	t.Parallel()
	lease := delegateLease{delegateID: "dlg_x<y>", generation: 1}
	at := time.Date(2026, 8, 23, 10, 0, 0, 0, time.UTC)
	got := delegateQuietAttentionContent(lease, delegateQuietWindow, at)
	if !strings.HasPrefix(got, "<delegate-notification") {
		t.Fatalf("expected delegate-notification wrapper, got %q", got)
	}
	// HTML-escaped delegate ID.
	if !strings.Contains(got, html.EscapeString("dlg_x<y>")) {
		t.Fatalf("expected escaped delegate ID in content, got %q", got)
	}
}

func TestDelegateQuietAttentionIDAndContent(t *testing.T) {
	t.Parallel()
	lease := delegateLease{delegateID: "dlg_1", generation: 3}
	id := delegateQuietAttentionID(lease)
	if id != "quiet:dlg_1:3:1" {
		t.Fatalf("quiet attention ID = %q, want quiet:dlg_1:3:1", id)
	}
	stretched := delegateQuietAttentionIDForStretch(lease, 5)
	if stretched != "quiet:dlg_1:3:5" {
		t.Fatalf("stretched ID = %q, want quiet:dlg_1:3:5", stretched)
	}
	content := delegateQuietAttentionContent(lease, delegateQuietWindow, time.Unix(1000, 0).UTC())
	if !strings.Contains(content, "dlg_1") {
		t.Fatalf("content = %q, missing delegate id", content)
	}
	if !strings.HasPrefix(content, "<delegate-notification") {
		t.Fatalf("content = %q, missing prefix", content)
	}
}

func TestDelegateQuietWatchdogNilGuards(t *testing.T) {
	t.Parallel()
	t.Run("tick_nil_session", func(t *testing.T) {
		t.Parallel()
		var s *Session
		if err := s.runDelegateQuietWatchdogTick(delegateLease{}, time.Now()); !errors.Is(err, errDelegateDeliveryReceiverUnavailable) {
			t.Fatalf("nil session error = %v, want %v", err, errDelegateDeliveryReceiverUnavailable)
		}
	})
	t.Run("start_nil_ctx", func(t *testing.T) {
		t.Parallel()
		s := &Session{}
		var ctx context.Context
		cancel := s.startDelegateQuietWatchdog(ctx, delegateLease{})
		if cancel == nil {
			t.Fatal("cancel should not be nil")
		}
		cancel()
	})
	t.Run("report_activity_nil_controller", func(t *testing.T) {
		t.Parallel()
		var c *delegateTreeController
		if err := c.ReportActivity(delegateLease{}, time.Now()); !errors.Is(err, errDelegateStaleLease) {
			t.Fatalf("nil controller: %v", err)
		}
	})
	t.Run("begin_quiet_attention_nil_receiver", func(t *testing.T) {
		t.Parallel()
		c := &delegateTreeController{}
		if _, err := c.BeginQuietAttention(nil, delegateLease{}, time.Now()); !errors.Is(err, errDelegateDeliveryReceiverUnavailable) {
			t.Fatalf("nil receiver error = %v, want %v", err, errDelegateDeliveryReceiverUnavailable)
		}
	})
	t.Run("complete_quiet_attention_nil_controller", func(t *testing.T) {
		t.Parallel()
		var c *delegateTreeController
		if err := c.CompleteQuietAttention(nil, false); !errors.Is(err, errDelegateStaleLease) {
			t.Fatalf("nil controller: %v", err)
		}
	})
}

const owedNews = "OWED_NEWS: the suite passed"

// owedNewsRoot is a conversation whose process died while its idle delegate was
// owed news. Nothing in the restored process works on that delegate, so only a
// notification wake of the root passes the news on. The wakes are queued for
// the test to serve, the way the serve loop's input channel does.
type owedNewsRoot struct {
	*Session
	fixture coldDelegateFixture
	wakes   atomic.Int32
	// told counts the model calls that showed the delegate its news.
	told atomic.Int32
	// calls counts the root's own model calls, from 0.
	calls atomic.Int32
	// reply answers the root's own model calls; an error refuses the call.
	reply func(call int) (llm.Response, error)
	// holdDelegate, when set, keeps the delegate in its model call.
	holdDelegate chan struct{}
}

// owedNewsModel is the model of the root and of its delegate, told apart by the
// news only the delegate is shown.
type owedNewsModel struct{ r *owedNewsRoot }

func (m owedNewsModel) Name() string { return "openai" }

func (m owedNewsModel) Complete(_ context.Context, req llm.Request) (llm.Response, error) {
	response, err := agenttest.FinalResponse("the delegate read it"), error(nil)
	if requestContainsText(req, owedNews) {
		m.r.told.Add(1)
		if m.r.holdDelegate != nil {
			<-m.r.holdDelegate
		}
	} else {
		response, err = m.r.reply(int(m.r.calls.Add(1)) - 1)
	}
	response.Provider, response.Model = m.Name(), req.Model
	return response, err
}

func (m owedNewsModel) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func newOwedNewsFixture(t *testing.T) coldDelegateFixture {
	t.Helper()
	fixture := newColdDelegateFixture(t, "")
	const attentionID = "watch:owed-news/1"
	appendColdAttentionRow(t, transcriptPath(fixture.stateDir, fixture.childID), fixture.childID, attentionID, owedNews)
	appendColdFixtureEvents(t, fixture, delegatestore.Event{
		Kind:            delegatestore.EventDelegateAttentionQueued,
		TS:              time.Unix(1_700_000_300, 0).UTC(),
		DelegateID:      fixture.delegateID,
		AttentionQueued: &delegatestore.AttentionQueued{AttentionID: attentionID, Committed: true},
	})
	return fixture
}

// killedProcess is the fixture as a process killed now leaves it. One that
// closes stops its delegates for good.
func killedProcess(t *testing.T, fixture coldDelegateFixture) coldDelegateFixture {
	t.Helper()
	image := filepath.Join(realTempDirForTest(t), "killed")
	copyCrashImage(t, fixture.stateDir, image)
	fixture.stateDir = image
	return fixture
}

func restoreOwedNewsRoot(t *testing.T, fixture coldDelegateFixture, reply func(call int) (llm.Response, error)) *owedNewsRoot {
	t.Helper()
	r := &owedNewsRoot{fixture: fixture, reply: reply}
	if r.reply == nil {
		r.reply = func(int) (llm.Response, error) { return agenttest.FinalResponse("noted"), nil }
	}
	fixture.client = llm.NewClient()
	fixture.client.Register(owedNewsModel{r})
	fixture.profile = withTestSessionNamer(fixture.client, NewOpenAIProfile("gpt-5.2"))
	r.Session = restoreSupervisionRoot(t, fixture, nil)
	r.SetNotifyFunc(func() { r.wakes.Add(1) })
	return r
}

// serveWakes runs the notification inputs the queued wakes start.
func (r *owedNewsRoot) serveWakes(t *testing.T) {
	t.Helper()
	for r.wakes.Swap(0) != 0 {
		if _, err := r.ProcessInputKind(tripwireCtx(t), "", nil, EntryNotification); err != nil {
			t.Fatalf("notification input: %v", err)
		}
	}
}

// requireTold serves the queued wakes and requires that they, or a turn before
// them, woke the delegate for its news once.
func (r *owedNewsRoot) requireTold(t *testing.T) {
	t.Helper()
	r.serveWakes(t)
	r.waitForDelegate(t)
	if told, starts := r.told.Load(), attentionRunStarts(t, r.fixture); told != 1 || starts != 1 {
		t.Fatalf("the delegate read its news %d times in %d runs, want once", told, starts)
	}
}

// waitForDelegate waits until the woken delegate rests again.
func (r *owedNewsRoot) waitForDelegate(t *testing.T) {
	t.Helper()
	if r.subagents.get(r.fixture.childID) == nil {
		t.Fatal("nothing woke the delegate for the news it is owed")
	}
	waitForStableSupervisionRun(t, r.Session, r.fixture.childID)
}

// News for a delegate whose wake an open question turned away goes out when the
// question's answer has run, however that turn ends.
func TestNewsOwedToADelegateGoesOutBehindTheAnsweredQuestion(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		fails bool
		hook  plugin.HookEvent
	}{
		{name: "answered"},
		{name: "the answer's turn fails", fails: true},
		{name: "a hook stops the answer's turn", hook: plugin.HookStop},
		{name: "a hook keeps the answer from the model", hook: plugin.HookUserPromptSubmit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := restoreOwedNewsRoot(t, newOwedNewsFixture(t), func(call int) (llm.Response, error) {
				switch {
				case call == 0:
					return agenttest.ToolCallResponse(agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())), nil
				case call == 1 && tc.fails:
					return llm.Response{}, refusedByProvider()
				}
				return agenttest.FinalResponse("noted"), nil
			})
			driveAsk(t, r.Session)
			r.serveWakes(t)
			if r.told.Load() != 0 {
				t.Fatal("the delegate was woken over an open question")
			}
			if tc.hook != "" {
				r.hookRunner = hooks.NewRunner(nil, "")
				r.hookRunner.Add(tc.hook, plugin.RegisteredHook{
					Matcher: "*", Type: "command", Timeout: 5,
					Command: `printf '%s' '{"continue":false,"stopReason":"enough"}'`,
				})
			}
			if _, err := r.ProcessInput(tripwireCtx(t), "Postgres", nil); (err != nil) != tc.fails {
				t.Fatalf("the answer's turn ended with %v", err)
			}
			r.requireTold(t)
		})
	}
}

// News that comes for a delegate while the session waits behind a prompt that a
// hook stopped goes out, and the session's own model is not asked for it.
func TestNewsOwedToADelegateGoesOutBehindAStoppedPrompt(t *testing.T) {
	t.Parallel()
	r := restoreOwedNewsRoot(t, newOwedNewsFixture(t), nil)
	r.ConsumeEventsLossless(func(events.SessionEvent) {}, func() {})
	r.mu.Lock()
	r.hookStoppedInput = true
	r.mu.Unlock()
	r.requireTold(t)
	if calls := r.calls.Load(); calls != 0 {
		t.Errorf("the session's own model was asked %d times", calls)
	}
}

// A Stop holds a delegate's news back with everything else, also over a restart;
// whatever the person sends next releases it.
func TestStopHoldsNewsOwedToADelegateUntilThePersonSpeaks(t *testing.T) {
	t.Parallel()
	input := []appwire.InputItem{{Type: "text", Text: "go on"}}
	for name, speak := range map[string]func(*Session) error{
		"start": func(s *Session) error {
			_, err := s.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: "next", Input: input})
			return err
		},
		"queue": func(s *Session) error {
			_, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "next", Input: input})
			return err
		},
		"steer": func(s *Session) error {
			_, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: "next", Input: input})
			return err
		},
	} {
		for _, restarted := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, restarted=%t", name, restarted), func(t *testing.T) {
				t.Parallel()
				fixture := newOwedNewsFixture(t)
				r := restoreOwedNewsRoot(t, fixture, nil)
				if _, err := r.InterruptClientMutation(tripwireCtx(t), appwire.TurnInterruptParams{ClientMutationID: "stop"}, func() {}); err != nil {
					t.Fatalf("stop: %v", err)
				}
				if restarted {
					r = restoreOwedNewsRoot(t, killedProcess(t, fixture), nil)
				}
				r.serveWakes(t)
				if r.told.Load() != 0 {
					t.Fatal("a stopped conversation woke its delegate")
				}
				if err := speak(r.Session); err != nil {
					t.Fatalf("%s after the stop: %v", name, err)
				}
				r.requireTold(t)
			})
		}
	}
}

// A goal keeps one input going for as long as it runs. News for a delegate goes
// out between its turns and doesn't wait for the goal to end.
func TestNewsOwedToADelegateGoesOutWhileAGoalRuns(t *testing.T) {
	t.Parallel()
	fixture := newOwedNewsFixture(t)
	startsInGoal := -1
	r := restoreOwedNewsRoot(t, fixture, func(call int) (llm.Response, error) {
		if call == 2 {
			startsInGoal = attentionRunStarts(t, fixture)
			return agenttest.ToolCallResponse(updateGoalCall("g1", "complete")), nil
		}
		return agenttest.FinalResponse("noted"), nil
	})
	r.getOrCreateGoalStore().Set("keep going", time.Now())
	if _, err := r.ProcessInput(tripwireCtx(t), "begin", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if startsInGoal != 1 {
		t.Fatalf("delegate runs started for the news while the goal ran = %d, want 1", startsInGoal)
	}
	r.requireTold(t)
}

// runHeldTurn runs a person's turn while the delegate stays in its model call,
// and returns the ends that turn announced.
func (r *owedNewsRoot) runHeldTurn(t *testing.T, wokenBefore bool) []events.SessionEndData {
	t.Helper()
	r.holdDelegate = make(chan struct{})
	collect := drainEvents(r.Session)
	if wokenBefore {
		r.serveWakes(t)
	}
	if _, err := r.ProcessInput(tripwireCtx(t), "hello", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	close(r.holdDelegate)
	r.waitForDelegate(t)
	r.Close()
	var ends []events.SessionEndData
	for _, ev := range collect() {
		if end, ok := ev.Data.(events.SessionEndData); ok && end.Reason == "input_complete" {
			ends = append(ends, end)
		}
	}
	return ends
}

// The turn behind which a delegate's news goes out still announces its own end.
func TestTurnThatWakesADelegateAnnouncesItsEnd(t *testing.T) {
	t.Parallel()
	r := restoreOwedNewsRoot(t, newOwedNewsFixture(t), nil)
	if ends := r.runHeldTurn(t, false); len(ends) != 1 {
		t.Fatalf("the person's turn announced %d ends, want 1", len(ends))
	}
}

// A conversation at rest reads idle while its delegate works on news it was
// woken for: that work is the delegate's to show, and nothing would correct the
// conversation's state when it ends.
func TestTurnThatEndsWhileAWokenDelegateWorksReadsIdle(t *testing.T) {
	t.Parallel()
	for _, wokenBefore := range []bool{false, true} {
		t.Run(fmt.Sprintf("woken before the turn=%t", wokenBefore), func(t *testing.T) {
			t.Parallel()
			ends := restoreOwedNewsRoot(t, newOwedNewsFixture(t), nil).runHeldTurn(t, wokenBefore)
			if len(ends) == 0 || ends[0].State != string(SessionIdle) {
				t.Fatalf("the person's turn announced the ends %+v, want one in state %q", ends, SessionIdle)
			}
		})
	}
}

// A stopped conversation that holds its delegate's news back reads idle: nothing
// moves it before the person does.
func TestStoppedConversationHoldingADelegatesNewsReadsIdle(t *testing.T) {
	t.Parallel()
	fixture := newOwedNewsFixture(t)
	r := restoreOwedNewsRoot(t, fixture, nil)
	if got := r.WireState(); got != string(SessionProcessing) {
		t.Fatalf("a conversation about to wake its delegate reads %q, want %q", got, SessionProcessing)
	}
	if _, err := r.InterruptClientMutation(tripwireCtx(t), appwire.TurnInterruptParams{ClientMutationID: "stop"}, func() {}); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if got := r.WireState(); got != string(SessionIdle) {
		t.Errorf("after the stop the conversation reads %q, want %q", got, SessionIdle)
	}
	if got := restoreOwedNewsRoot(t, killedProcess(t, fixture), nil).WireState(); got != string(SessionIdle) {
		t.Errorf("after a restart the stopped conversation reads %q, want %q", got, SessionIdle)
	}
}

// A generation that finishes with attention still owed hands off to an
// attention successor only after it has announced its own result: while the
// tail is about to announce, the delegate is refused an attention wake; the
// parent then holds the original generation's delivery ahead of the
// successor's, and sees the original idle before the successor runs.
func TestDelegateAttentionSuccessorFollowsItsPredecessorsResult(t *testing.T) {
	t.Parallel()
	fixture := newOwnedJobDrainFixture(t)
	delegateID := fixture.result.DelegateID

	var mu sync.Mutex
	var lifecycles []string
	stream := fixture.parent.Events()
	stop := make(chan struct{})
	collected := make(chan struct{})
	record := func(ev events.SessionEvent) {
		if data, ok := ev.Data.(events.DelegateUpdatedData); ok && data.DelegateID == delegateID {
			mu.Lock()
			lifecycles = append(lifecycles, data.Lifecycle)
			mu.Unlock()
		}
	}
	go func() {
		defer close(collected)
		for {
			select {
			case ev := <-stream:
				record(ev)
			case <-stop:
				// select picks at random among ready cases, so events
				// already buffered when stop closes are drained here.
				for {
					select {
					case ev, ok := <-stream:
						if !ok {
							return
						}
						record(ev)
					default:
						return
					}
				}
			}
		}
	}()

	var wakeEligible []bool
	updateSessionTestConfig(fixture.child.sess, func(cfg *testConfig) {
		cfg.subagentBeforeGenerationAnnounced = func(*subagent) {
			c := fixture.parent.delegateController
			c.mu.Lock()
			eligible := c.delegateAttentionWakeEligibleLocked(delegateID)
			c.mu.Unlock()
			mu.Lock()
			wakeEligible = append(wakeEligible, eligible)
			mu.Unlock()
		}
	})

	fixture.releaseAndWait(t)
	fixture.requireHandledResult(t, 3, "owned shell handled")
	close(stop)
	<-collected

	mu.Lock()
	defer mu.Unlock()
	if len(wakeEligible) == 0 {
		t.Fatal("the finalize tail never reached its announcement")
	}
	if wakeEligible[0] {
		t.Fatal("an attention successor was eligible to start before the original generation announced its result")
	}
	pending, err := attentionReader.Pending(transcriptPath(fixture.parent.stateDir, fixture.parent.id), fixture.parent.id)
	if err != nil {
		t.Fatalf("read parent stable attention: %v", err)
	}
	if len(pending) != 2 || !strings.HasSuffix(pending[0], "/delivery/1") || !strings.HasSuffix(pending[1], "/delivery/2") {
		t.Fatalf("parent pending stable attention = %#v, want generation 1's delivery ahead of generation 2's", pending)
	}
	firstIdle, secondRun := -1, -1
	for i, lifecycle := range lifecycles {
		if lifecycle == string(delegateLifecycleIdle) && firstIdle < 0 {
			firstIdle = i
		}
		if lifecycle == string(delegateLifecycleRunning) && firstIdle >= 0 && secondRun < 0 {
			secondRun = i
		}
	}
	if firstIdle < 0 || secondRun < 0 {
		t.Fatalf("delegate lifecycles seen = %v, want the original's idle and then the successor running", lifecycles)
	}
}

func TestSubagentOwnedJobDrainQuietYield(t *testing.T) {
	t.Parallel()
	for _, reportFirst := range []bool{false, true} {
		name := "wait before report"
		if reportFirst {
			name = "quiet housekeeping preserves report"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			drainClock := newOwnedJobDrainClock()
			env := newHeldJobEnvironment(t.TempDir())
			afterShell := make(chan struct{})
			steps := []func(llm.Request) llm.Response{func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{ID: "owned-test", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
			}}
			if reportFirst {
				steps = append(steps,
					func(llm.Request) llm.Response {
						return quietYieldResponse("reported", `{"content":"passed","next":"send_and_end_turn","output":{}}`)
					},
					func(llm.Request) llm.Response {
						close(afterShell)
						return quietYieldResponse("quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
					},
					func(llm.Request) llm.Response {
						return quietYieldResponse("unexpected", `{"content":"overwritten","next":"send_and_end_turn","output":{}}`)
					},
				)
			} else {
				steps = append(steps,
					func(llm.Request) llm.Response {
						return quietYieldResponse("quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
					},
					func(llm.Request) llm.Response {
						return quietYieldResponse("missing", `{"content":"missing output","next":"send_and_end_turn"}`)
					},
					func(llm.Request) llm.Response {
						return quietYieldResponse("reported", `{"content":"passed","next":"send_and_end_turn","output":{}}`)
					},
				)
			}
			adapter := newFakeAdapter("openai", steps...)
			parent := newSession(t, withEnv(env), withAdapter(adapter), withClock(drainClock), withStateDir(t.TempDir()), withConfig(minimalTestSessionConfig(t)))
			t.Cleanup(env.releaseJob)
			ctx := tripwireCtx(t)
			result := parent.createDelegate(ctx, delegateArgs{Task: "run go test", ResultSchema: map[string]any{
				"type": "object", "properties": map[string]any{}, "additionalProperties": false,
			}})
			if result.Err != nil {
				t.Fatal(result.Err)
			}
			_, childID, err := transcriptsearch.DecodeRef(result.TranscriptRef)
			if err != nil {
				t.Fatal(err)
			}
			child := parent.subagents.get(childID)
			child.mu.Lock()
			runDone := child.done
			child.mu.Unlock()
			select {
			case <-drainClock.drainEntered:
			case <-runDone:
				child.mu.Lock()
				defer child.mu.Unlock()
				t.Fatalf("delegate finished before entering drain: status %s, result %q, requests %d", child.status, child.result, len(adapter.Requests()))
			case <-ctx.Done():
				t.Fatal("delegate did not enter its drain")
			}
			if got := len(adapter.Requests()); got != 2 {
				t.Fatalf("provider requests before the shell finished = %d, want 2", got)
			}
			if got := len(rootPendingAttention(parent)); got != 0 {
				t.Fatalf("parent attention items before the shell finished = %d, want none", got)
			}
			env.releaseJob()
			select {
			case <-runDone:
			case <-ctx.Done():
				t.Fatal("delegate did not finish its drain")
			}
			if reportFirst {
				waitForOwnedJobDrainGeneration(t, child, afterShell, "reported shell completion attention")
			}
			requireQuietToolResult(t, child.sess, "quiet")
			wantRequests := 3
			if !reportFirst {
				wantRequests = 4
				if res := communicateToolResult(t, child.sess, "missing"); !res.IsError {
					t.Error("the required final output was omitted without a tool error")
				}
			}
			if requests := adapter.Requests(); len(requests) != wantRequests || !requestsContain(requests[2:], "child shell complete") {
				t.Fatalf("provider requests = %d, want %d including shell completion after the drain", len(requests), wantRequests)
			}
			packet := loadDelegateTerminalPacket(t, parent, result.DelegateID)
			aggregate := delegateAggregateSnapshot(t, parent.delegateController, result.DelegateID)
			if aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeCompleted || packet.Kind != delegatestore.PacketReported || string(packet.Message) != `"passed"` || string(packet.StructuredResult) != `{}` {
				t.Fatalf("terminal packet = %+v, want one completed report with empty structured output", packet)
			}
		})
	}
}

func TestSubagentOwnedJobDrainQuietHousekeepingKeepsEarlierReport(t *testing.T) {
	t.Parallel()
	profile := WithCommunicateOutputSchema(NewOpenAIProfile("gpt-5.2"), map[string]any{
		"type": "object", "properties": map[string]any{"count": map[string]any{"type": "integer"}},
		"required": []string{"count"},
	})
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
		return quietYieldResponse("reported", `{"content":"passed","output":{"count":0}}`)
	}, func(llm.Request) llm.Response {
		return quietYieldResponse("housekeeping", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
	})
	cfg := minimalTestSessionConfig(t)
	cfg.spawn.depth, cfg.spawn.parentSessionID = 1, "test-parent"
	s := newSession(t, withProfile(profile), withAdapter(adapter), withConfig(cfg), withStateDir(t.TempDir()))
	ctx := tripwireCtx(t)
	if reply, err := s.ProcessInput(ctx, "report now", nil); err != nil || reply != "passed" {
		t.Fatalf("reply=%q, err=%v, want passed", reply, err)
	}
	enqueueCompletedJobNotification(t, s, "last-owned-job")
	if _, err := s.drainJobTreeKeepingReport(ctx); err != nil {
		t.Fatal(err)
	}
	requireQuietToolResult(t, s, "housekeeping")
	if reply, ok := s.communicatedReply(); !ok || reply != "passed" {
		t.Fatalf("report after housekeeping = %q (%v), want passed", reply, ok)
	}
	structured, ok := s.communicateStructured().(map[string]any)
	if !ok || structured["count"] != json.Number("0") || len(adapter.Requests()) != 2 {
		t.Fatalf("structured result after housekeeping=%#v, provider requests=%d, want count 0 and two requests", structured, len(adapter.Requests()))
	}
}

func TestSubagentOwnedJobDrainStandingWatchDoesNotAllowQuietYield(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(llm.ToolCallData{ID: "watch", Name: "job_watch", Arguments: json.RawMessage(`{"operation":"create","source":"self","after_seconds":3600}`)})
	}, func(llm.Request) llm.Response {
		return quietYieldResponse("quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
	}, func(llm.Request) llm.Response {
		return quietYieldResponse("reported", `{"content":"passed","output":{}}`)
	})
	parent := newSession(t, withAdapter(adapter), withStateDir(t.TempDir()), withConfig(minimalTestSessionConfig(t)))
	ctx := tripwireCtx(t)
	result := parent.createDelegate(ctx, delegateArgs{Task: "watch and report", ResultSchema: map[string]any{"type": "object"}})
	if result.Err != nil {
		t.Fatal(result.Err)
	}
	_, childID, err := transcriptsearch.DecodeRef(result.TranscriptRef)
	if err != nil {
		t.Fatal(err)
	}
	child := parent.subagents.get(childID)
	child.mu.Lock()
	done := child.done
	child.mu.Unlock()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("delegate did not report after dead-wait refusal")
	}
	if communicateToolResult(t, child.sess, "watch").IsError || !communicateToolResult(t, child.sess, "quiet").IsError || len(adapter.Requests()) != 3 {
		t.Fatal("the standing watch must install successfully but not permit a report-required yield")
	}
	if packet := loadDelegateTerminalPacket(t, parent, result.DelegateID); packet.Kind != delegatestore.PacketReported || string(packet.StructuredResult) != `{}` {
		t.Fatalf("terminal packet = %+v, want a report with empty structured output", packet)
	}
}

func TestSubagentOwnedJobDrainQuietYieldAwakesForNestedDelegate(t *testing.T) {
	t.Parallel()
	adapter := newMessagingAdapter("NESTED-WAITER", "NESTED-LEAF-A", "NESTED-LEAF-B")
	drainClock := newOwnedJobDrainClock()
	leafAWokeCoordinator := make(chan struct{})
	adapter.script("NESTED-WAITER", func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(
			llm.ToolCallData{ID: "spawn-a", Name: "delegate", Arguments: json.RawMessage(`{"prompt":"NESTED-LEAF-A: report proof A"}`)},
			llm.ToolCallData{ID: "spawn-b", Name: "delegate", Arguments: json.RawMessage(`{"prompt":"NESTED-LEAF-B: report proof B"}`)},
		)
	}, func(llm.Request) llm.Response {
		return quietYieldResponse("quiet-nested-1", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
	}, func(req llm.Request) llm.Response {
		if requestContainsText(req, "LEAF-A-PROOF") {
			close(leafAWokeCoordinator)
		}
		return quietYieldResponse("quiet-nested-2", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
	}, func(llm.Request) llm.Response {
		return agenttest.FinalResponse("nested proof received")
	})
	leafAEntered, releaseLeafA := make(chan struct{}), make(chan struct{})
	leafBEntered, releaseLeafB := make(chan struct{}), make(chan struct{})
	releaseA := sync.OnceFunc(func() { close(releaseLeafA) })
	releaseB := sync.OnceFunc(func() { close(releaseLeafB) })
	adapter.script("NESTED-LEAF-A", func(llm.Request) llm.Response {
		close(leafAEntered)
		<-releaseLeafA
		return agenttest.FinalResponse("LEAF-A-PROOF")
	})
	adapter.script("NESTED-LEAF-B", func(llm.Request) llm.Response {
		close(leafBEntered)
		<-releaseLeafB
		return agenttest.FinalResponse("LEAF-B-PROOF")
	})
	parent := newMessagingRoot(t, adapter, func(c *SessionConfig) {
		*c = minimalTestSessionConfig(t)
		c.StateDir, c.MaxSubagentDepth, c.clock = t.TempDir(), 2, drainClock
	})
	t.Cleanup(releaseA)
	t.Cleanup(releaseB)
	ctx := tripwireCtx(t)
	result := parent.createDelegate(ctx, delegateArgs{Task: "NESTED-WAITER: coordinate the leaves"})
	if result.Err != nil {
		t.Fatal(result.Err)
	}
	_, id, err := transcriptsearch.DecodeRef(result.TranscriptRef)
	if err != nil {
		t.Fatal(err)
	}
	child := parent.subagents.get(id)
	child.mu.Lock()
	done := child.done
	child.mu.Unlock()
	for _, signal := range []<-chan struct{}{leafAEntered, leafBEntered, drainClock.drainEntered} {
		select {
		case <-signal:
		case <-ctx.Done():
			t.Fatal("worker never reached the drain with both nested delegates held")
		}
	}
	if got := len(adapter.requestsFor("NESTED-WAITER")); got != 2 || len(rootPendingAttention(parent)) != 0 {
		t.Fatalf("worker made %d requests or reported before the leaves could answer", got)
	}
	requireQuietToolResult(t, child.sess, "quiet-nested-1")
	releaseA()
	// Worker A's report must wake the coordinator while Worker B is still held.
	select {
	case <-leafAWokeCoordinator:
	case <-ctx.Done():
		t.Fatal("first nested worker report did not wake the quiet-parked coordinator while its sibling was still running")
	}
	releaseB()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("the second leaf's report did not wake and finish the worker")
	}
	requests := adapter.requestsFor("NESTED-WAITER")
	if len(requests) != 4 || !requestContainsText(requests[2], "LEAF-A-PROOF") || !requestContainsText(requests[3], "LEAF-B-PROOF") {
		t.Fatalf("worker requests = %d, want four with LEAF-A-PROOF in #3 and LEAF-B-PROOF in #4", len(requests))
	}
	if packet := loadDelegateTerminalPacket(t, parent, result.DelegateID); packet.Kind != delegatestore.PacketReported || string(packet.Message) != `"nested proof received"` {
		t.Fatalf("terminal packet = %+v, want the worker's one report after both nested wakes", packet)
	}
}

func TestSubagentOwnedJobDrainQuietYieldDefersSubagentStopHook(t *testing.T) {
	t.Parallel()
	assistantAndCommunicate := func(text, id, args string) llm.Response {
		resp := quietYieldResponse(id, args)
		resp.Message.Content = append([]llm.ContentPart{{Kind: llm.ContentText, Text: text}}, resp.Message.Content...)
		return resp
	}
	// stopBlockedSteps drives a Stop-blocked alternate report, a dead quiet
	// yield, a live background check, then the post-completion quiet yield
	// whose refusal depends on the finished job having settled.
	stopBlockedSteps := []func(llm.Request) llm.Response{
		// 1. Premature report with no background work -> blocked by Stop.
		func(llm.Request) llm.Response {
			return assistantAndCommunicate("PREMATURE_NO_WORK", "premature-no-work", `{"content":"premature without job"}`)
		},
		// 2. Quiet yield without outstanding work after block must be refused.
		func(llm.Request) llm.Response {
			return quietYieldResponse("dead-quiet-after-block", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
		// 3. Start background check after dead-wait refusal, then attempt premature report while check runs -> blocked by Stop.
		func(req llm.Request) llm.Response {
			deadQuiet := findRequestToolResult(req.Messages, "dead-quiet-after-block")
			if deadQuiet == nil || !deadQuiet.IsError {
				return assistantAndCommunicate("DEAD_WAIT_NOT_REFUSED", "bad-report", `{"content":"dead wait unexpectedly succeeded"}`)
			}
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "owned-job", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
		},
		func(llm.Request) llm.Response {
			return assistantAndCommunicate("PREMATURE_WHILE_RUNNING", "premature-running", `{"content":"premature while running"}`)
		},
		// 4. Quiet yield to wait for the running background check (verifying first-winner capture rejected premature-running while Stop ran).
		func(req llm.Request) llm.Response {
			premature := findRequestToolResult(req.Messages, "premature-running")
			contentStr := ""
			if premature != nil {
				contentStr, _ = premature.Content.(string)
			}
			if !strings.Contains(contentStr, `"accepted":false`) {
				return assistantAndCommunicate("SECOND_WINNER_LEAKED", "leaked-report", `{"content":"competing call won while Stop was active"}`)
			}
			return quietYieldResponse("quiet-wait-check", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
		// 5. On notification wake after check finishes, try quiet yield without having settled a report -> refused, then send final report.
		func(llm.Request) llm.Response {
			return quietYieldResponse("post-check-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
		func(req llm.Request) llm.Response {
			postCheckQuiet := findRequestToolResult(req.Messages, "post-check-quiet")
			if postCheckQuiet == nil || !postCheckQuiet.IsError {
				return assistantAndCommunicate("POST_CHECK_QUIET_NOT_REFUSED", "bad-post-check", `{"content":"post-check quiet yield unexpectedly succeeded"}`)
			}
			return assistantAndCommunicate("POST_BLOCK_DRAIN_ASSISTANT_PROOF", "verified-report", `{"content":"verified post-check report"}`)
		},
	}
	stopBlockedStopDecisions := []string{
		`{"decision":"block","reason":"start background check first"}`,
		`{"decision":"block","reason":"start background check first"}`,
		`{"decision":"block","reason":"wait for background check"}`,
		`{"decision":"block","reason":"wait for background check"}`,
		`{}`,
	}

	for _, tc := range []struct {
		name               string
		decision           string
		childStopDecisions []string
		steerDuringHook    string
		resultSchema       map[string]any
		steps              []func(llm.Request) llm.Response
		stopAtDrain        bool
		parkFinalization   bool
		// driveLeftoverAttention provokes the survivor of its own completion:
		// a completion row the generation leaves armed starts a successor
		// generation at the next wake, whose SubagentStop would be a duplicate
		// for a delegate that already settled its report. The harness drives it
		// explicitly so the count is judged after that generation settles
		// rather than racing the wake.
		driveLeftoverAttention bool
		// wantHookCount is the SubagentStop dispatch count the case expects; 0
		// means 1. wantStdinLast, when set, is a substring of the last
		// dispatch's stdin rather than the first's.
		wantHookCount      int
		wantStdinLast      string
		wantFiredAtDrain   bool
		wantStdinSubstring string
		wantFinalReport    string
		wantStructured     string
	}{
		{
			name:     "reports_on_wake",
			decision: `{"decision":"block","reason":"include HOOK_REVIEWED_PROOF"}`,
			steps: []func(llm.Request) llm.Response{
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "owned-job", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
				},
				func(llm.Request) llm.Response {
					return quietYieldResponse("quiet-1", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
				},
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("POST_DRAIN_ASSISTANT_PROOF", "report-1", `{"content":"initial report"}`)
				},
				func(req llm.Request) llm.Response {
					if !requestContainsText(req, "HOOK_REVIEWED_PROOF") {
						return assistantAndCommunicate("MISSING_HOOK_FEEDBACK", "report-2", `{"content":"missing hook feedback"}`)
					}
					return assistantAndCommunicate("FINAL_REVIEWED_ASSISTANT", "report-2", `{"content":"final reviewed report"}`)
				},
			},
			wantFiredAtDrain:   false,
			wantStdinSubstring: "POST_DRAIN_ASSISTANT_PROOF",
			wantFinalReport:    `"final reviewed report"`,
		},
		{
			name:     "nudged_after_drain",
			decision: `{}`,
			steps: []func(llm.Request) llm.Response{
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "owned-job", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
				},
				func(llm.Request) llm.Response {
					return quietYieldResponse("quiet-1", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
				},
				func(llm.Request) llm.Response {
					return quietYieldResponse("quiet-2", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
				},
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("POST_NUDGE_ASSISTANT_PROOF", "report-1", `{"content":"nudged report"}`)
				},
			},
			wantFiredAtDrain:   false,
			wantStdinSubstring: "POST_NUDGE_ASSISTANT_PROOF",
			wantFinalReport:    `"nudged report"`,
		},
		{
			name:     "already_reported_preserves_predrain_hook",
			decision: `{}`,
			steps: []func(llm.Request) llm.Response{
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "owned-job", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
				},
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("PRE_DRAIN_ASSISTANT_PROOF", "report-1", `{"content":"reported early"}`)
				},
				func(llm.Request) llm.Response {
					return quietYieldResponse("quiet-housekeeping", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
				},
			},
			driveLeftoverAttention: true,
			wantFiredAtDrain:       true,
			wantStdinSubstring:     "PRE_DRAIN_ASSISTANT_PROOF",
			wantFinalReport:        `"reported early"`,
		},
		{
			name:     "subtree_stop_during_quiet_drain_suppresses_hook",
			decision: `{}`,
			steps: []func(llm.Request) llm.Response{
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "owned-job", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
				},
				func(llm.Request) llm.Response {
					return quietYieldResponse("quiet-1", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
				},
			},
			stopAtDrain:      true,
			wantFiredAtDrain: false,
		},
		{
			name:               "stop_blocked_report_then_quiet_yield",
			decision:           `{}`,
			childStopDecisions: stopBlockedStopDecisions,
			steps:              stopBlockedSteps,
			wantFiredAtDrain:   false,
			wantStdinSubstring: "POST_BLOCK_DRAIN_ASSISTANT_PROOF",
			wantFinalReport:    `"verified post-check report"`,
		},
		{
			// The same sequence with the finished job's finalization held
			// right after its stable attention arm, before the delivered
			// acknowledgement and the running-map delete. The notification wake
			// must still refuse the post-check quiet yield: the completion is
			// already the delegate's, so the finalizing job is not drainable
			// work.
			name:               "stop_blocked_report_then_quiet_yield_parked_finalization",
			decision:           `{}`,
			childStopDecisions: stopBlockedStopDecisions,
			steps:              stopBlockedSteps,
			parkFinalization:   true,
			wantFiredAtDrain:   false,
			wantStdinSubstring: "POST_BLOCK_DRAIN_ASSISTANT_PROOF",
			wantFinalReport:    `"verified post-check report"`,
		},
		{
			name:     "already_settled_report_allows_quiet_yield_after_later_block",
			decision: `{}`,
			childStopDecisions: []string{
				`{}`,
				`{"decision":"block","reason":"keep the first settled report"}`,
			},
			steps: []func(llm.Request) llm.Response{
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "owned-job", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
				},
				// Settled primary report (Stop call #1 allows).
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("SETTLED_PRIMARY_PROOF", "primary-report", `{"content":"settled primary report"}`)
				},
				// Housekeeping notification wake: attempted replacement report is blocked by Stop call #2, then quiet yield succeeds without outstanding work because primary-report already settled.
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("BLOCKED_HOUSEKEEPING_DRAFT", "housekeeping-draft", `{"content":"blocked housekeeping draft"}`)
				},
				func(llm.Request) llm.Response {
					return quietYieldResponse("quiet-keep-settled", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
				},
			},
			driveLeftoverAttention: true,
			wantFiredAtDrain:       true,
			wantStdinSubstring:     "SETTLED_PRIMARY_PROOF",
			wantFinalReport:        `"settled primary report"`,
		},
		{
			// The successor a leftover row drives says something of its own, so
			// its stop is a new one the hook must review even though the report
			// it carries is unchanged.
			name:     "successor_assistant_turn_fires_hook_again",
			decision: `{}`,
			steps: []func(llm.Request) llm.Response{
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "owned-job", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
				},
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("PRE_DRAIN_ASSISTANT_PROOF", "report-1", `{"content":"reported early"}`)
				},
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("POST_WAKE_ASSISTANT_PROOF", "report-2", `{"content":"reported early"}`)
				},
				func(llm.Request) llm.Response {
					return quietYieldResponse("quiet-after-wake", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
				},
			},
			driveLeftoverAttention: true,
			wantFiredAtDrain:       true,
			wantHookCount:          2,
			wantStdinSubstring:     "PRE_DRAIN_ASSISTANT_PROOF",
			wantStdinLast:          "POST_WAKE_ASSISTANT_PROOF",
			wantFinalReport:        `"reported early"`,
		},
		{
			// The successor settles a report whose text the delegate already
			// sent. It is still a report of its own, so the stop is reviewed:
			// the harness compares report identity, not text.
			name:     "successor_repeats_report_text_fires_hook_again",
			decision: `{}`,
			steps: []func(llm.Request) llm.Response{
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "owned-job", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
				},
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("PRE_DRAIN_ASSISTANT_PROOF", "report-1", `{"content":"reported early"}`)
				},
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(rawCommunicateCall("report-2", `{"content":"reported early"}`))
				},
			},
			driveLeftoverAttention: true,
			wantFiredAtDrain:       true,
			wantHookCount:          2,
			wantStdinSubstring:     "PRE_DRAIN_ASSISTANT_PROOF",
			wantStdinLast:          `"reason":"complete"`,
			wantFinalReport:        `"reported early"`,
		},
		{
			// The successor answers the completion with assistant text and no
			// terminal report. That text is what the hook receives.
			name:     "successor_text_without_report_fires_hook_again",
			decision: `{}`,
			steps: []func(llm.Request) llm.Response{
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "owned-job", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
				},
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("PRE_DRAIN_ASSISTANT_PROOF", "report-1", `{"content":"reported early"}`)
				},
				func(llm.Request) llm.Response {
					res := quietYieldResponse("quiet-after-wake", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
					res.Message.Content = append([]llm.ContentPart{{Kind: llm.ContentText, Text: "POST_WAKE_ASSISTANT_PROOF"}}, res.Message.Content...)
					return res
				},
			},
			driveLeftoverAttention: true,
			wantFiredAtDrain:       true,
			wantHookCount:          2,
			wantStdinSubstring:     "PRE_DRAIN_ASSISTANT_PROOF",
			wantStdinLast:          "POST_WAKE_ASSISTANT_PROOF",
			wantFinalReport:        `"reported early"`,
		},
		{
			// Prose, then a tool-only acknowledgement. The prose is what the
			// generation said, so its stop is reviewed even though the last
			// turn carries no text.
			name:     "successor_prose_before_tool_only_ack_fires_hook",
			decision: `{}`,
			steps: []func(llm.Request) llm.Response{
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "owned-job", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
				},
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("PRE_DRAIN_ASSISTANT_PROOF", "report-1", `{"content":"reported early"}`)
				},
				func(llm.Request) llm.Response {
					res := agenttest.ToolCallResponse(llm.ToolCallData{ID: "peek", Name: "job_list", Arguments: json.RawMessage(`{}`)})
					res.Message.Content = append([]llm.ContentPart{{Kind: llm.ContentText, Text: "POST_WAKE_PROSE"}}, res.Message.Content...)
					return res
				},
				func(llm.Request) llm.Response {
					return quietYieldResponse("quiet-after-prose", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
				},
			},
			driveLeftoverAttention: true,
			wantFiredAtDrain:       true,
			wantHookCount:          2,
			wantStdinSubstring:     "PRE_DRAIN_ASSISTANT_PROOF",
			// The payload still carries the last turn, which is the tool-only
			// acknowledgement; the prose is what made the stop a new one.
			wantStdinLast:   `"reason":"complete"`,
			wantFinalReport: `"reported early"`,
		},
		{
			// Commentary the generation already spoke survives a Stop block on a
			// later, tool-only report: the veto discards that turn's draft, not
			// the prose the hook never reviewed.
			name:     "successor_commentary_survives_vetoed_tool_only_ack",
			decision: `{}`,
			childStopDecisions: []string{
				`{}`,
				`{"decision":"block","reason":"keep looking at the job"}`,
			},
			steps: []func(llm.Request) llm.Response{
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "owned-job", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
				},
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("PRE_DRAIN_ASSISTANT_PROOF", "report-1", `{"content":"reported early"}`)
				},
				// The wake inspects the finished job and says what it sees.
				func(llm.Request) llm.Response {
					res := agenttest.ToolCallResponse(llm.ToolCallData{ID: "peek", Name: "job_list", Arguments: json.RawMessage(`{}`)})
					res.Message.Content = append([]llm.ContentPart{{Kind: llm.ContentText, Text: "POST_WAKE_COMMENTARY"}}, res.Message.Content...)
					return res
				},
				// A tool-only report Stop blocks, then a quiet yield: the blocked
				// turn carried no text, so the commentary is still unreviewed.
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("", "blocked-report", `{"content":"checking the job"}`)
				},
				func(llm.Request) llm.Response {
					return quietYieldResponse("quiet-after-block", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
				},
			},
			driveLeftoverAttention: true,
			wantFiredAtDrain:       true,
			wantHookCount:          2,
			wantStdinSubstring:     "PRE_DRAIN_ASSISTANT_PROOF",
			wantStdinLast:          `"reason":"complete"`,
			wantFinalReport:        `"reported early"`,
		},
		{
			// The first block of a report takes back that draft's prose. A second
			// block of the same held report reviews the draft it already took
			// back, so commentary written beside the retry still counts and
			// the stop is reviewed.
			name:     "successor_commentary_beside_reblocked_report_fires_hook",
			decision: `{}`,
			childStopDecisions: []string{
				`{}`,
				`{"decision":"block","reason":"keep looking at the job"}`,
				`{"decision":"block","reason":"still looking at the job"}`,
			},
			steps: []func(llm.Request) llm.Response{
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "owned-job", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
				},
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("PRE_DRAIN_ASSISTANT_PROOF", "report-1", `{"content":"reported early"}`)
				},
				// A report draft Stop blocks: the draft's prose is taken back.
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("BLOCKED_FIRST_DRAFT", "blocked-draft", `{"content":"checking the job"}`)
				},
				// The retry of the same held report carries commentary; Stop
				// blocks it again, and that is a new thing to review.
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("POST_BLOCK_COMMENTARY", "reblocked-draft", `{"content":"still checking the job"}`)
				},
				func(llm.Request) llm.Response {
					return quietYieldResponse("quiet-after-reblock", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
				},
			},
			driveLeftoverAttention: true,
			wantFiredAtDrain:       true,
			wantHookCount:          2,
			wantStdinSubstring:     "PRE_DRAIN_ASSISTANT_PROOF",
			wantStdinLast:          `"reason":"complete"`,
			wantFinalReport:        `"reported early"`,
		},
		{
			// The negative control for the case above: the same re-blocked
			// report with no commentary beside the retry is not new speech, so
			// the hook stays silent.
			name:     "successor_reblocked_report_without_commentary_stays_silent",
			decision: `{}`,
			childStopDecisions: []string{
				`{}`,
				`{"decision":"block","reason":"keep looking at the job"}`,
				`{"decision":"block","reason":"still looking at the job"}`,
			},
			steps: []func(llm.Request) llm.Response{
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "owned-job", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
				},
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("PRE_DRAIN_ASSISTANT_PROOF", "report-1", `{"content":"reported early"}`)
				},
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("BLOCKED_FIRST_DRAFT", "blocked-draft", `{"content":"checking the job"}`)
				},
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("", "reblocked-draft", `{"content":"still checking the job"}`)
				},
				func(llm.Request) llm.Response {
					return quietYieldResponse("quiet-after-reblock", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
				},
			},
			driveLeftoverAttention: true,
			wantFiredAtDrain:       true,
			wantHookCount:          1,
			wantFinalReport:        `"reported early"`,
		},
		{
			// The wake re-sends the same short status text with no new report.
			// It spoke, so the stop is reviewed.
			name:     "successor_repeats_status_text_fires_hook",
			decision: `{}`,
			steps: []func(llm.Request) llm.Response{
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "owned-job", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
				},
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("PRE_DRAIN_ASSISTANT_PROOF", "report-1", `{"content":"reported early"}`)
				},
				func(llm.Request) llm.Response {
					res := quietYieldResponse("quiet-again", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
					res.Message.Content = append([]llm.ContentPart{{Kind: llm.ContentText, Text: "PRE_DRAIN_ASSISTANT_PROOF"}}, res.Message.Content...)
					return res
				},
			},
			driveLeftoverAttention: true,
			wantFiredAtDrain:       true,
			wantHookCount:          2,
			wantStdinSubstring:     "PRE_DRAIN_ASSISTANT_PROOF",
			wantStdinLast:          "PRE_DRAIN_ASSISTANT_PROOF",
			wantFinalReport:        `"reported early"`,
		},
		{
			name:            "steer_during_post_drain_subagent_stop_preserves_drain_report",
			decision:        `{}`,
			steerDuringHook: "STEER_DURING_SUBAGENT_STOP_KEEP",
			resultSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"ok": map[string]any{"type": "boolean"}},
				"required":   []any{"ok"},
			},
			steps: []func(llm.Request) llm.Response{
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "owned-job", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
				},
				func(llm.Request) llm.Response {
					return quietYieldResponse("quiet-1", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
				},
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("DRAIN_STRUCTURED_PROOF", "drain-report", `{"content":"drain report","output":{"ok":true}}`)
				},
				func(req llm.Request) llm.Response {
					if !requestContainsText(req, "STEER_DURING_SUBAGENT_STOP_KEEP") {
						return assistantAndCommunicate("MISSING_STEER", "bad-steer", `{"content":"steer missing","output":{"ok":false}}`)
					}
					return quietYieldResponse("quiet-after-steer", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
				},
			},
			wantFiredAtDrain:   false,
			wantStdinSubstring: "DRAIN_STRUCTURED_PROOF",
			wantFinalReport:    `"drain report"`,
			wantStructured:     `{"ok":true}`,
		},
		{
			name:            "steer_during_post_drain_subagent_stop_allows_replacement_report",
			decision:        `{}`,
			steerDuringHook: "STEER_DURING_SUBAGENT_STOP_REPLACE",
			resultSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"ok": map[string]any{"type": "boolean"}},
				"required":   []any{"ok"},
			},
			steps: []func(llm.Request) llm.Response{
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "owned-job", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
				},
				func(llm.Request) llm.Response {
					return quietYieldResponse("quiet-1", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
				},
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("DRAIN_INITIAL_PROOF", "drain-report", `{"content":"drain report","output":{"ok":true}}`)
				},
				func(req llm.Request) llm.Response {
					if !requestContainsText(req, "STEER_DURING_SUBAGENT_STOP_REPLACE") {
						return assistantAndCommunicate("MISSING_STEER", "bad-steer", `{"content":"steer missing","output":{"ok":true}}`)
					}
					return assistantAndCommunicate("REPLACED_AFTER_STEER_PROOF", "replacement-report", `{"content":"updated after steer","output":{"ok":false}}`)
				},
			},
			wantFiredAtDrain:   false,
			wantStdinSubstring: "DRAIN_INITIAL_PROOF",
			wantFinalReport:    `"updated after steer"`,
			wantStructured:     `{"ok":false}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			drainClock := newOwnedJobDrainClock()
			workDir := t.TempDir()
			env := newHeldJobEnvironment(workDir)
			hookLog := filepath.Join(workDir, "subagent-stop-stdin.jsonl")
			cmd := "(cat; printf '\\n') >> " + shellquote.Literal(hookLog) + "; printf '%s' " + shellquote.Literal(tc.decision)
			hookMap := map[string]any{"SubagentStop": []any{
				map[string]any{"matcher": "*", "hooks": []any{map[string]any{"type": "command", "command": cmd}}},
			}}
			if len(tc.childStopDecisions) > 0 {
				stopCounter := filepath.Join(workDir, "child-stop-count")
				var cases strings.Builder
				for i, d := range tc.childStopDecisions {
					cases.WriteString(strconv.Itoa(i+1) + ") printf '%s' " + shellquote.Literal(d) + " ;;\n")
				}
				stopCmd := "n=0; [ -f " + shellquote.Literal(stopCounter) + " ] && n=$(cat " + shellquote.Literal(stopCounter) + "); n=$((n+1)); printf '%s' \"$n\" > " + shellquote.Literal(stopCounter) + "; case \"$n\" in\n" + cases.String() + "*) printf '{}' ;;\nesac"
				hookMap["Stop"] = []any{
					map[string]any{"matcher": "*", "hooks": []any{map[string]any{"type": "command", "command": stopCmd}}},
				}
			}
			hooksRaw, err := json.Marshal(map[string]any{"hooks": hookMap})
			if err != nil {
				t.Fatal(err)
			}
			pluginDir := writePluginHooks(t, "subagent-stop-probe", string(hooksRaw))

			cfg := minimalTestSessionConfig(t)
			cfg.PluginDirs = []string{pluginDir}
			cfg.testOnly.sandboxProber = bwrapCapableProber(workDir)
			// successorStarted closes when a request reaches the provider from a
			// generation other than the predecessor: the child's done channel
			// is no longer the one this test captured. The predecessor re-arms
			// pending attention before it closes its own done channel, so the
			// successor can start while the predecessor is still running.
			successorStarted := make(chan struct{})
			var successorOnce sync.Once
			var successorMu sync.Mutex
			var successorChild *subagent
			var predecessorDone <-chan struct{}
			var successorDone chan struct{}
			steps := tc.steps
			if tc.driveLeftoverAttention {
				steps = make([]func(llm.Request) llm.Response, len(tc.steps))
				for i, step := range tc.steps {
					steps[i] = func(req llm.Request) llm.Response {
						successorMu.Lock()
						child, predecessor := successorChild, predecessorDone
						successorMu.Unlock()
						if child != nil && predecessor != nil {
							child.mu.Lock()
							done := child.done
							child.mu.Unlock()
							if done != predecessor {
								successorOnce.Do(func() {
									successorMu.Lock()
									successorDone = done
									successorMu.Unlock()
									close(successorStarted)
								})
							}
						}
						return step(req)
					}
				}
			}
			adapter := newFakeAdapter("openai", steps...)
			parent := newSession(t, withEnv(env), withAdapter(adapter), withClock(drainClock), withStateDir(t.TempDir()), withConfig(cfg))
			t.Cleanup(env.releaseJob)

			ctx := tripwireCtx(t)
			dArgs := delegateArgs{Task: "run job and report", ResultSchema: tc.resultSchema}
			if len(tc.childStopDecisions) > 0 {
				dArgs.Sandbox = "off"
			}
			result := parent.createDelegate(ctx, dArgs)
			if result.Err != nil {
				t.Fatal(result.Err)
			}
			_, childID, err := transcriptsearch.DecodeRef(result.TranscriptRef)
			if err != nil {
				t.Fatal(err)
			}
			child := parent.subagents.get(childID)
			child.mu.Lock()
			runDone := child.done
			child.mu.Unlock()
			successorMu.Lock()
			successorChild = child
			predecessorDone = runDone
			successorMu.Unlock()

			select {
			case <-drainClock.drainEntered:
			case <-runDone:
				t.Fatalf("delegate finished before entering drain: status=%s result=%q", child.status, child.result)
			case <-ctx.Done():
				t.Fatal("delegate did not enter owned-job drain")
			}

			_, statErr := os.Stat(hookLog)
			firedAtDrain := statErr == nil
			if firedAtDrain != tc.wantFiredAtDrain {
				earlyLog, _ := os.ReadFile(hookLog)
				t.Fatalf("SubagentStop fired before drain = %v (statErr=%v), want %v; earlyLog=%s", firedAtDrain, statErr, tc.wantFiredAtDrain, earlyLog)
			}

			if tc.stopAtDrain {
				if _, _, _, stopErr := parent.delegateController.StopSubtree(rootDelegateActor(parent.delegateRootSessionID), result.DelegateID); stopErr != nil {
					t.Fatalf("StopSubtree: %v", stopErr)
				}
			}
			if tc.steerDuringHook != "" {
				var steerOnce sync.Once
				updateSessionTestConfig(child.sess, func(testCfg *testConfig) {
					testCfg.subagentBeforeSettlement = func(*subagent) {
						steerOnce.Do(func() {
							steered := (delegateRuntime{owner: parent}).send(ctx, result.DelegateID, tc.steerDuringHook, 0)
							if steered.result.Err != nil || steered.result.Action != "steered" {
								t.Errorf("steer after post-drain SubagentStop = %+v", steered.result)
							}
						})
					}
				})
			}
			var waitParkedFinalization, releaseParkedFinalization func()
			if tc.parkFinalization {
				// The drain is parked after the pre-check quiet yield, so the
				// child's next tool after the completion wake is the post-check
				// quiet yield this test judges.
				waitParkedFinalization, releaseParkedFinalization = parkStableAttentionFinalization(ctx, t, child)
			}
			var shellDone <-chan struct{}
			if tc.driveLeftoverAttention {
				// The owned shell's done channel closes once its finalization
				// returns, wake callback included, so the drive below waits for
				// this rather than racing the automatic launch.
				shellJobID := liveOwnedShellJobID(t, child.sess.jobManager)
				shellDone, _ = child.sess.jobManager.jobDone(shellJobID)
			}
			env.releaseJob()
			if tc.parkFinalization {
				waitParkedFinalization()
				releaseParkedFinalization()
			}
			select {
			case <-runDone:
			case <-ctx.Done():
				t.Fatal("delegate did not finish after releasing background job")
			}
			if tc.driveLeftoverAttention {
				// The pre-drain report leaves the finished job's completion row
				// armed. The generation that owns it runs the turn that presents
				// it, so this drive starts no successor; a row left behind starts
				// one, whose SubagentStop is counted below.
				select {
				case <-shellDone:
				case <-ctx.Done():
					t.Fatal("owned shell did not finalize")
				}
				parent.driveChildIfNotStopGated(child)
				select {
				case <-successorStarted:
				case <-ctx.Done():
					t.Fatal("leftover attention row drove no successor generation")
				}
				successorMu.Lock()
				done := successorDone
				successorMu.Unlock()
				select {
				case <-done:
				case <-ctx.Done():
					t.Fatal("successor generation did not finish")
				}
			}
			if tc.stopAtDrain {
				if raw, readErr := os.ReadFile(hookLog); readErr == nil {
					t.Fatalf("stopped quiet-parked generation ran SubagentStop: %q", raw)
				} else if !os.IsNotExist(readErr) {
					t.Fatalf("stat SubagentStop log: %v", readErr)
				}
				return
			}

			rawLog, err := os.ReadFile(hookLog)
			if err != nil {
				t.Fatalf("read SubagentStop stdin log: %v", err)
			}
			wantHookCount := tc.wantHookCount
			if wantHookCount == 0 {
				wantHookCount = 1
			}
			lines := strings.Split(strings.TrimSpace(string(rawLog)), "\n")
			if len(lines) != wantHookCount {
				t.Fatalf("SubagentStop invocation count = %d, want %d:\n%s", len(lines), wantHookCount, rawLog)
			}
			if !strings.Contains(lines[0], tc.wantStdinSubstring) {
				t.Fatalf("SubagentStop stdin = %s, want substring %q", lines[0], tc.wantStdinSubstring)
			}
			if tc.wantStdinLast != "" && !strings.Contains(lines[len(lines)-1], tc.wantStdinLast) {
				t.Fatalf("last SubagentStop stdin = %s, want substring %q", lines[len(lines)-1], tc.wantStdinLast)
			}
			packet := loadDelegateTerminalPacket(t, parent, result.DelegateID)
			if packet.Kind != delegatestore.PacketReported || string(packet.Message) != tc.wantFinalReport {
				t.Fatalf("terminal packet = %+v, want message %s", packet, tc.wantFinalReport)
			}
			if tc.wantStructured != "" && string(packet.StructuredResult) != tc.wantStructured {
				t.Fatalf("terminal packet StructuredResult = %s, want %s", packet.StructuredResult, tc.wantStructured)
			}
		})
	}
}

// subagentStartSentinel is the only text the fixture hook injects, so a
// request that carries it carries the hook's additionalContext and nothing the
// model or the test itself wrote.
const subagentStartSentinel = "SUBAGENT-START-SENTINEL"

// subagentStartFixture is a root session whose plugin declares a SubagentStart
// command hook matching the default child ("subagent"), the hook appending each
// run and its stdin to files so the test can count runs and read the identity
// the hook saw.
type subagentStartFixture struct {
	root    *Session
	adapter *agenttest.ScriptedAdapter
	marker  string
	stdin   string
}

// newSubagentStartFixture builds the root with one command hook per spec. A
// spec with an empty marker is the plain context hook; any spec may carry its
// own script.
func newSubagentStartFixture(t *testing.T, specs ...subagentStartHookSpec) subagentStartFixture {
	t.Helper()
	return newSubagentStartFixtureWithResponder(t, func(llm.Request) llm.Response {
		return agenttest.FinalResponse("child done")
	}, specs...)
}

// newSubagentStartFixtureWithResponder is newSubagentStartFixture with the
// child's scripted model reply chosen by the test: a run that must count as
// "already communicated" has to answer with the communicate tool, not bare text.
func newSubagentStartFixtureWithResponder(t *testing.T, respond func(llm.Request) llm.Response, specs ...subagentStartHookSpec) subagentStartFixture {
	t.Helper()
	dir := t.TempDir()
	marker := filepath.Join(dir, "subagent-start-runs")
	stdinPath := filepath.Join(dir, "subagent-start-input.jsonl")
	if len(specs) == 0 {
		specs = []subagentStartHookSpec{{}}
	}
	hooks := make([]any, 0, len(specs))
	for _, spec := range specs {
		hooks = append(hooks, map[string]any{"type": "command", "command": spec.script(marker, stdinPath)})
	}
	hooksJSON, err := json.Marshal(map[string]any{"hooks": map[string]any{"SubagentStart": []any{
		map[string]any{"matcher": "subagent", "hooks": hooks},
	}}})
	if err != nil {
		t.Fatalf("encode hooks.json: %v", err)
	}
	pluginDir := writePluginHooks(t, "toolsmith", string(hooksJSON))

	client := llm.NewClient()
	adapter := &agenttest.ScriptedAdapter{Provider: "openai", Responder: respond}
	client.Register(adapter)
	root := newSession(t, withClient(client), withConfig(SessionConfig{
		StateDir:         t.TempDir(),
		PluginDirs:       []string{pluginDir},
		MaxSubagentDepth: 2,
		ForceRealIO:      true,
		AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
		testOnly: testConfig{
			skipGitSnapshot:            true,
			minimalSystemPrompt:        true,
			sandboxProber:              bwrapCapableProber(t.TempDir()),
			disableDelegateIdleRelease: true,
		},
	}))
	return subagentStartFixture{root: root, adapter: adapter, marker: marker, stdin: stdinPath}
}

// subagentStartHookSpec is one SubagentStart command hook. When command is set
// it is used verbatim; otherwise the hook is the plain sentinel-context hook and
// output is printed after the run marker.
type subagentStartHookSpec struct {
	command string
}

func (spec subagentStartHookSpec) script(marker, stdinPath string) string {
	if spec.command != "" {
		return spec.command
	}
	output := `{"hookSpecificOutput":{"hookEventName":"SubagentStart","additionalContext":"` + subagentStartSentinel + `"}}`
	return "cat >> " + shellquote.Literal(stdinPath) +
		"; printf 'run\\n' >> " + shellquote.Literal(marker) +
		"; printf '%s' " + shellquote.Literal(output)
}

// subagentStartWarnings collects the root's warnings while the session runs,
// so a test can assert on the operator-facing lines without closing the root.
type subagentStartWarnings struct {
	mu   sync.Mutex
	seen []events.WarningData
}

func collectSubagentStartWarnings(sess *Session) *subagentStartWarnings {
	collected := &subagentStartWarnings{}
	go func() {
		for ev := range sess.Events() {
			if warning, ok := ev.Data.(events.WarningData); ok {
				collected.mu.Lock()
				collected.seen = append(collected.seen, warning)
				collected.mu.Unlock()
			}
		}
	}()
	return collected
}

func (c *subagentStartWarnings) snapshot() []events.WarningData {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]events.WarningData(nil), c.seen...)
}

// createDelegateThroughTheTool drives the `delegate` tool the model calls, not
// the legacy spawnAgent path, and returns the tool's decoded creation result.
func (f subagentStartFixture) createDelegateThroughTheTool(t *testing.T) delegateCreateResult {
	t.Helper()
	res := f.root.execTool(context.Background(), llm.ToolCallData{
		ID:        "subagent-start-create",
		Name:      "delegate",
		Arguments: json.RawMessage(`{"prompt":"harness task","delegation_allowance":0}`),
	}, "")
	if res.IsError {
		t.Fatalf("delegate tool failed: %s", res.Output)
	}
	var created delegateCreateResult
	if err := json.Unmarshal([]byte(res.Output), &created); err != nil {
		t.Fatalf("decode delegate tool result: %v (%s)", err, res.Output)
	}
	if created.ChildSessionID == "" || created.DelegateID == "" {
		t.Fatalf("delegate tool returned no ids: %s", res.Output)
	}
	return created
}

// waitForChildRunComplete waits for the child's current run to finish. The
// session reaches SessionIdle inside the run's settle, before the run's finalize
// tail clears sub.running, and a launch that lands in that window is steered
// into the run instead of starting a new one — so the test waits on the run
// itself.
func (f subagentStartFixture) waitForChildRunComplete(t *testing.T, childID string) *subagent {
	t.Helper()
	sub := f.root.getSub(childID)
	if sub == nil {
		t.Fatalf("delegate child %q is not retained", childID)
	}
	sub.mu.Lock()
	done := sub.done
	sub.mu.Unlock()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatalf("timed out waiting for delegate child %q to finish its run", childID)
	}
	return sub
}

// firstRequestFor returns the first provider request the child made.
func firstRequestFor(t *testing.T, adapter *agenttest.ScriptedAdapter, childID string) llm.Request {
	t.Helper()
	var request llm.Request
	testwait.Until(t, "the child's first provider request", func() bool {
		for _, candidate := range adapter.Requests() {
			if candidate.SessionID == childID {
				request = candidate
				return true
			}
		}
		return false
	})
	return request
}

// subagentStartRunCount counts the runs the fixture hook recorded.
func subagentStartRunCount(t *testing.T, marker string) int {
	t.Helper()
	raw, err := os.ReadFile(marker)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatalf("read hook marker: %v", err)
	}
	return len(strings.Fields(string(raw)))
}

// subagentStartHookContextTurns counts the child's hook-context steering turns
// that carry the sentinel, and reports whether each one is the wrapped text
// deliverHookContext queues.
func subagentStartHookContextTurns(child *Session) (int, bool) {
	count := 0
	wrapped := true
	// Older turns may be stubbed out of resident history, so read them hydrated.
	for _, turn := range child.hydrateResidentTurns(func(turn schema.Turn) bool {
		return turn.Kind == schema.TurnSteering && turn.SteeringKind == events.SteeringKindHookContext
	}) {
		if !strings.Contains(turn.Message.Text(), subagentStartSentinel) {
			continue
		}
		count++
		if turn.Message.Text() != wrapHookContext(subagentStartSentinel) {
			wrapped = false
		}
	}
	return count, wrapped
}

// TestSubagentStart_FiresOnceForADelegateToolSpawn proves the hook fires for a
// delegate the model created through the delegate tool, not only the legacy
// spawnAgent path, and that its context reaches the child's first request.
func TestSubagentStart_FiresOnceForADelegateToolSpawn(t *testing.T) {
	fixture := newSubagentStartFixture(t)
	created := fixture.createDelegateThroughTheTool(t)

	request := firstRequestFor(t, fixture.adapter, created.ChildSessionID)
	if got := requestText(request); !strings.Contains(got, subagentStartSentinel) {
		t.Fatalf("the child's first request omitted the SubagentStart context:\n%s", got)
	}

	if got := subagentStartRunCount(t, fixture.marker); got != 1 {
		t.Fatalf("SubagentStart hook runs = %d, want exactly one for one delegate", got)
	}

	child := fixture.root.getSub(created.ChildSessionID)
	if child == nil || child.sess == nil {
		t.Fatalf("delegate child %q is not retained", created.ChildSessionID)
	}
	if count, wrapped := subagentStartHookContextTurns(child.sess); count != 1 || !wrapped {
		t.Fatalf("child hook-context turns = %d (wrapped=%v), want exactly one wrapped copy", count, wrapped)
	}

	// The hook runs on the parent's runner but must see the CHILD's identity:
	// the agent type a matcher targets, and the child session id.
	raw, err := os.ReadFile(fixture.stdin)
	if err != nil {
		t.Fatalf("read hook input: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	var in struct {
		AgentID   string `json:"agent_id"`
		AgentType string `json:"agent_type"`
	}
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &in); err != nil {
		t.Fatalf("decode hook input: %v (%s)", err, lines[len(lines)-1])
	}
	if in.AgentID != created.ChildSessionID {
		t.Errorf("hook agent_id = %q, want the child session id %q", in.AgentID, created.ChildSessionID)
	}
	if in.AgentType != "subagent" {
		t.Errorf("hook agent_type = %q, want subagent", in.AgentType)
	}
}

// TestSubagentStart_SecondLaunchDoesNotDuplicateContext proves the delivery
// dedupe: the hook fires again for a second run on the same child, but a child
// that already holds its context receives no copy.
func TestSubagentStart_SecondLaunchDoesNotDuplicateContext(t *testing.T) {
	fixture := newSubagentStartFixture(t)
	created := fixture.createDelegateThroughTheTool(t)
	sub := fixture.waitForChildRunComplete(t, created.ChildSessionID)
	child := sub.sess

	relaunchDelegateThroughSend(t, fixture.root, created.DelegateID, "second assignment")
	fixture.waitForChildRunComplete(t, created.ChildSessionID)

	if got := subagentStartRunCount(t, fixture.marker); got != 2 {
		t.Fatalf("SubagentStart hook runs = %d, want one per launch (2)", got)
	}
	if count, wrapped := subagentStartHookContextTurns(child); count != 1 || !wrapped {
		t.Fatalf("child hook-context turns after the second launch = %d (wrapped=%v), want the single copy it already held", count, wrapped)
	}
}

// The in-flight boundary indexes the projection CompleteModelRequest returns,
// so it moves with every row that projection removes: a late steer it drops,
// and a bound steer it lifts to the tail.
func TestDelegateControllerModelRequestShiftsInFlightBoundary(t *testing.T) {
	t.Run("late steer", func(t *testing.T) {
		c, runtime := newControllerWithSteerRuntime(t)
		lease := delegateLease{delegateID: "dlg_target", generation: 1}
		runtime.mu.Lock()
		runtime.history = []schema.Turn{schema.NewTurn(schema.TurnUserInput, llm.User("prior"))}
		runtime.mu.Unlock()
		claim, err := c.BeginModelRequest(lease)
		if err != nil {
			t.Fatalf("BeginModelRequest: %v", err)
		}
		if _, err := c.Steer(context.Background(), rootDelegateActor("root-session"), lease.delegateID, "late steer"); err != nil {
			t.Fatalf("Steer: %v", err)
		}
		// [prior, late steer, in-flight]: the dropped steer sits below the boundary.
		runtime.mu.Lock()
		runtime.history = append(runtime.history, schema.NewTurn(schema.TurnAssistant, llm.Assistant("in flight")))
		runtime.turnBoundaries = replay.Boundaries{InFlight: 2, Image: 2}
		runtime.mu.Unlock()
		projection := runtime.delegateModelHistorySnapshotWithCoverage()
		presented, scope, err := c.CompleteModelRequest(claim, projection.turns, replay.Scope{Boundaries: projection.boundaries})
		if err != nil {
			t.Fatalf("CompleteModelRequest: %v", err)
		}
		if len(presented) != 2 || scope.Boundaries.InFlight != 1 || scope.Boundaries.Image != 1 || presented[scope.Boundaries.InFlight].Kind != schema.TurnAssistant {
			t.Fatalf("projected %d turns with boundaries (in-flight %d, image %d), want 2 and (1, 1) at the in-flight turn", len(presented), scope.Boundaries.InFlight, scope.Boundaries.Image)
		}
	})

	t.Run("bound steer", func(t *testing.T) {
		c, runtime := newControllerWithSteerRuntime(t)
		lease := delegateLease{delegateID: "dlg_target", generation: 1}
		if _, err := c.Steer(context.Background(), rootDelegateActor("root-session"), lease.delegateID, "bound steer"); err != nil {
			t.Fatalf("Steer: %v", err)
		}
		// [bound steer, in-flight]: lifting the steer to the tail moves the
		// in-flight turn one position left.
		runtime.mu.Lock()
		runtime.history = append(runtime.history, schema.NewTurn(schema.TurnAssistant, llm.Assistant("in flight")))
		runtime.turnBoundaries = replay.Boundaries{InFlight: 1, Image: 1}
		runtime.mu.Unlock()
		claim, err := c.BeginModelRequest(lease)
		if err != nil {
			t.Fatalf("BeginModelRequest: %v", err)
		}
		projection := runtime.delegateModelHistorySnapshotWithCoverage()
		presented, scope, err := c.CompleteModelRequest(claim, projection.turns, replay.Scope{Boundaries: projection.boundaries})
		if err != nil {
			t.Fatalf("CompleteModelRequest: %v", err)
		}
		if len(presented) != 2 || scope.Boundaries.InFlight != 0 || scope.Boundaries.Image != 0 || presented[scope.Boundaries.InFlight].Kind != schema.TurnAssistant {
			t.Fatalf("projected %d turns with boundaries (in-flight %d, image %d), want 2 and (0, 0) at the in-flight turn", len(presented), scope.Boundaries.InFlight, scope.Boundaries.Image)
		}
	})
}

func TestDelegateControllerModelRequestUsesOutgoingReplayScope(t *testing.T) {
	profile := namedInstanceProfile("ant", "anthropic", "claude-sonnet-4-5")
	runtime := newSession(t, withAdapter(&fakeAdapter{name: "ant"}), withProfile(profile))
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	runtime.delegateController = c
	c.mu.Lock()
	c.live[lease.delegateID].bindFixtureRuntime(runtime)
	c.mu.Unlock()
	prior := assistantThinkingTurn("ant", "claude-opus-4-6", "claude-opus-4-6")
	prior.StableTurnID = "turn_prior_model"
	runtime.mu.Lock()
	runtime.history = []schema.Turn{prior}
	runtime.turnBoundaries.InFlight = len(runtime.history)
	runtime.mu.Unlock()
	ctx := context.WithValue(context.Background(), delegateRunLeaseContextKey{}, lease)
	var timings events.RoundTimings
	prepared, err := runtime.prepareModelRequestWithError(ctx, 1, &timings)
	history := prepared.history
	if err != nil {
		t.Fatalf("prepare delegate model request: %v", err)
	}
	if hasContentKind(history, llm.ContentThinking) {
		t.Fatalf("delegate request replayed thinking from a different anthropic model: %#v", history)
	}
	if !hasContentKind(history, llm.ContentText) {
		t.Fatalf("delegate request stripped ordinary answer text: %#v", history)
	}
}

// The held-row filter drops turns from the projection, so every turn after a
// dropped one moves one position left; the in-flight boundary is an index into
// the projection, and a drop strictly before it must move the boundary with it
// — the same rule the resident drop applies to replay.Boundaries.InFlight. Unshifted,
// the run's first in-flight turn falls below the boundary and loses its N4
// exemption: a same-protocol fallback that changes models mid-run strips its
// thinking from the outgoing request.
func TestHeldAttentionDropShiftsTheInFlightBoundary(t *testing.T) {
	profile := namedInstanceProfile("ant", "anthropic", "claude-sonnet-4-5")
	runtime := newSession(t, withAdapter(&fakeAdapter{name: "ant"}), withProfile(profile))
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	runtime.delegateController = c
	c.mu.Lock()
	c.live[lease.delegateID].bindFixtureRuntime(runtime)
	c.mu.Unlock()

	const heldID = "delegate:dlg_worker/delivery/1/reopened/2"
	held := schema.NewTurn(schema.TurnSteering, llm.User("held report"))
	held.AttentionID = heldID
	inFlight := assistantThinkingTurn("ant", "claude-opus-4-6", "claude-opus-4-6")
	runtime.mu.Lock()
	runtime.history = []schema.Turn{held, inFlight}
	runtime.turnBoundaries.InFlight = 1
	runtime.mu.Unlock()
	c.seedAttentionRowForTest("dlg_target", heldID, true)
	if err := c.holdDelegateAttention("dlg_target", heldID, 1); err != nil {
		t.Fatalf("hold attention: %v", err)
	}

	ctx := context.WithValue(context.WithValue(context.Background(), delegateRunLeaseContextKey{}, lease), delegateAttentionRunContextKey{}, struct{}{})
	var timings events.RoundTimings
	prepared, err := runtime.prepareModelRequestWithError(ctx, 1, &timings)
	history := prepared.history
	if err != nil {
		t.Fatalf("prepare delegate model request: %v", err)
	}
	if !hasContentKind(history, llm.ContentThinking) {
		t.Fatalf("the held-row drop moved the in-flight boundary past the run's first turn, stripping its thinking on the model switch: %#v", history)
	}
}

type delegateBlockingContextStrategy struct {
	spyStrategy
	entered chan struct{}
	release chan struct{}
}

func (s *delegateBlockingContextStrategy) ManageContext(ctx context.Context, _ *[]schema.Turn, _ int, _ func(events.EventKind, events.EventData)) error {
	close(s.entered)
	select {
	case <-s.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
