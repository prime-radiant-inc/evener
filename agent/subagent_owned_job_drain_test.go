package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/llm"
)

// heldJobEnvironment stands in for the process launcher: its one streamed
// command runs until releaseJob or a Signal, then reports a fixed output. No
// host process exists, so nothing outside a synctest bubble keeps it busy.
type heldJobEnvironment struct {
	execenv.ExecutionEnvironment
	started     chan struct{}
	release     chan struct{}
	releaseOnce sync.Once
	signaled    chan struct{}
	signalOnce  sync.Once
}

func newHeldJobEnvironment(dir string) *heldJobEnvironment {
	return &heldJobEnvironment{
		ExecutionEnvironment: execenv.NewLocalExecutionEnvironment(dir),
		started:              make(chan struct{}),
		release:              make(chan struct{}),
		signaled:             make(chan struct{}),
	}
}

func (e *heldJobEnvironment) releaseJob() {
	e.releaseOnce.Do(func() { close(e.release) })
}

func (e *heldJobEnvironment) StreamCommand(_ context.Context, _, _ string, _ map[string]string, out io.Writer) (*execenv.StreamHandle, error) {
	close(e.started)
	return &execenv.StreamHandle{
		Wait: func() (int, error) {
			<-e.release
			_, _ = out.Write([]byte("child shell complete"))
			return 0, nil
		},
		Signal: func() {
			e.signalOnce.Do(func() { close(e.signaled) })
			e.releaseJob()
		},
	}, nil
}

type ownedJobDrainClock struct {
	clock.Clock
	drainEntered chan struct{}
	drainOnce    sync.Once
	onDrainStop  func()
}

type ownedJobDrainTicker struct {
	clock.Ticker
	onStop func()
}

func (t *ownedJobDrainTicker) Stop() {
	if t.onStop != nil {
		t.onStop()
	}
	t.Ticker.Stop()
}

func (t *ownedJobDrainTicker) Reset(d time.Duration) { t.Ticker.Reset(d) }

func newOwnedJobDrainClock() *ownedJobDrainClock {
	return &ownedJobDrainClock{
		Clock:        clock.Real(),
		drainEntered: make(chan struct{}),
	}
}

func (c *ownedJobDrainClock) NewTicker(d time.Duration) clock.Ticker {
	ticker := c.Clock.NewTicker(d)
	if d == drainRecheckInterval {
		c.drainOnce.Do(func() { close(c.drainEntered) })
		return &ownedJobDrainTicker{
			Ticker: ticker,
			onStop: func() {
				if c.onDrainStop != nil {
					c.onDrainStop()
				}
			},
		}
	}
	return ticker
}

type ownedJobDrainFixture struct {
	parent       *Session
	child        *subagent
	env          *heldJobEnvironment
	adapter      *fakeAdapter
	shellHandled chan struct{}
	freshHandled chan struct{}
	drainClock   *ownedJobDrainClock
	result       delegateResult
	shellJobID   string
	runDone      <-chan struct{}
	// releaseParked unblocks a park hook built by
	// newOwnedJobDrainFixtureWithParkedHook. The caller runs it once the
	// fixture and any watch the hook needs are in place.
	releaseParked func()
}

func newOwnedJobDrainFixture(t *testing.T) *ownedJobDrainFixture {
	t.Helper()
	return newOwnedJobDrainFixtureWithParkedHook(t, nil)
}

// newOwnedJobDrainFixtureWithParkedHook builds the same fixture with a
// jobTreeDrainParked hook installed on the parent at creation, so the hook is
// inherited by the child's own drain. A test uses it to place work at an exact
// point inside the child's drain instead of racing its recheck ticker; a nil
// hook is the plain fixture.
//
// The child reaches its drain's park before this function returns, so a hook
// that needs the fixture or a watch installed afterwards would fire too early.
// Such a hook selects on ready and cancelled (t.Context().Done()): ready closes
// once the fixture and watch are in place, and cancelled closes before any
// t.Cleanup (including parent.Close) runs so a setup failure unblocks the hook
// without firing into a nil fixture.
func newOwnedJobDrainFixtureWithParkedHook(t *testing.T, parked func(*Session, <-chan struct{}, <-chan struct{})) *ownedJobDrainFixture {
	t.Helper()
	ready := make(chan struct{})
	var readyOnce sync.Once
	idleReported := make(chan struct{})
	shellHandled := make(chan struct{})
	freshHandled := make(chan struct{})
	drainClock := newOwnedJobDrainClock()
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(llm.ToolCallData{
			ID:        "owned-shell",
			Name:      "shell",
			Arguments: json.RawMessage(`{"command":"owned shell","mode":"background"}`),
			Type:      "function",
		})
	}, func(llm.Request) llm.Response {
		close(idleReported)
		return agenttest.FinalResponse("waiting for owned shell")
	}, func(llm.Request) llm.Response {
		close(shellHandled)
		return agenttest.FinalResponse("owned shell handled")
	}, func(llm.Request) llm.Response {
		close(freshHandled)
		return agenttest.FinalResponse("fresh notification handled")
	})
	client := llm.NewClient()
	client.Register(adapter)
	env := newHeldJobEnvironment(t.TempDir())
	var parkedHook func(*Session)
	if parked != nil {
		parkedHook = func(s *Session) {
			parked(s, ready, t.Context().Done())
		}
	}
	parent, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), env, SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
		clock:            drainClock,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
			jobTreeDrainParked:  parkedHook,
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { parent.Close() })
	t.Cleanup(env.releaseJob)

	result := parent.createDelegate(context.Background(), delegateArgs{
		Task: "run an owned background shell",
	})
	if result.Err != nil {
		t.Fatalf("createDelegate: %v", result.Err)
	}
	_, childID, err := decodeRef(result.TranscriptRef)
	if err != nil {
		t.Fatalf("decodeRef(%q): %v", result.TranscriptRef, err)
	}
	child := parent.subagents.get(childID)
	if child == nil {
		t.Fatalf("subagent %s not found", childID)
	}

	select {
	case <-env.started:
	case <-time.After(30 * time.Second): // TRIPWIRE: real signal from a background goroutine/job; 30s only fires on a genuine hang.
		t.Fatal("child shell did not start")
	}
	select {
	case <-idleReported:
	case <-time.After(30 * time.Second): // TRIPWIRE: real signal from a background goroutine/job; 30s only fires on a genuine hang.
		t.Fatal("child did not report its interim result")
	}
	select {
	case <-drainClock.drainEntered:
	case <-time.After(30 * time.Second): // TRIPWIRE: real signal from a background goroutine/job; 30s only fires on a genuine hang.
		t.Fatal("subagent did not enter its owned job-tree drain")
	}

	shellJobID := liveOwnedShellJobID(t, child.sess.jobManager)
	child.mu.Lock()
	runDone := child.done
	child.mu.Unlock()

	return &ownedJobDrainFixture{
		parent:        parent,
		child:         child,
		env:           env,
		adapter:       adapter,
		shellHandled:  shellHandled,
		freshHandled:  freshHandled,
		drainClock:    drainClock,
		result:        result,
		shellJobID:    shellJobID,
		runDone:       runDone,
		releaseParked: func() { readyOnce.Do(func() { close(ready) }) },
	}
}

func liveOwnedShellJobID(t *testing.T, manager *jobManager) string {
	t.Helper()
	manager.mu.Lock()
	defer manager.mu.Unlock()
	var shellJobID string
	for jobID, run := range manager.running {
		if run == nil || run.rec == nil || run.rec.Type != jobstore.JobShell {
			continue
		}
		if shellJobID != "" {
			t.Fatalf("multiple live child-owned shell jobs: %q and %q", shellJobID, jobID)
		}
		shellJobID = jobID
	}
	if shellJobID == "" {
		t.Fatal("registered child has no live owned shell job")
	}
	return shellJobID
}

func loadDelegateTerminalPacket(t *testing.T, owner *Session, delegateID string) delegatestore.TerminalPacket {
	t.Helper()
	events, err := owner.delegateController.store.Load()
	if err != nil {
		t.Fatalf("load stable delegate events: %v", err)
	}
	var packet *delegatestore.TerminalPacket
	for i := range events {
		if events[i].DelegateID != delegateID || events[i].TerminalPrepared == nil {
			continue
		}
		value := cloneDelegateTerminalPacket(events[i].TerminalPrepared.Packet)
		packet = &value
	}
	if packet == nil {
		t.Fatalf("stable delegate %s has no canonical terminal packet", delegateID)
	}
	return *packet
}

func TestSubagentDrainRestoresParentDriveCallbackForFreshChildNotification(t *testing.T) {
	t.Parallel()
	fixture := newOwnedJobDrainFixture(t)
	fixture.releaseAndWait(t)
	fixture.requireHandledResult(t, 3, "owned shell handled")

	if err := armOwnedJobDrainAttention(fixture.child.sess, "delegate:fresh-child-job", "fresh-child-job"); err != nil {
		t.Fatalf("arm fresh child attention: %v", err)
	}
	select {
	case <-fixture.freshHandled:
	case <-time.After(30 * time.Second): // TRIPWIRE: real signal from a background goroutine/job; 30s only fires on a genuine hang.
		t.Fatal("fresh child notification did not reach the restored parent drive callback")
	}
	requests := fixture.adapter.Requests()
	if len(requests) != 4 {
		t.Fatalf("provider requests = %d, want exactly one fresh notification turn after the drained run", len(requests))
	}
	if !requestsContain(requests[3:], "fresh-child-job") {
		t.Fatalf("fresh notification request did not contain the child job: %+v", requests[3:])
	}
}

// Attention armed at drain return reaches the model in the drain's own
// continuation turn, alongside the owned shell's completion, and that turn
// consumes it: no post-drain drive turn shows the model the same item again
// (#3725). The restored parent drive itself is pinned by
// TestSubagentDrainRestoresParentDriveCallbackForFreshChildNotification.
func TestSubagentAttentionArmedAtDrainReturnIsConsumedByTheContinuation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fixture := newOwnedJobDrainFixture(t)
		var armOnce sync.Once
		fixture.drainClock.onDrainStop = func() {
			armOnce.Do(func() {
				if err := armOwnedJobDrainAttention(fixture.child.sess, "delegate:restore-order-job", "restore-order-job"); err != nil {
					t.Errorf("arm drain-return attention: %v", err)
				}
			})
		}
		fixture.env.releaseJob()
		waitForOwnedJobDrainGeneration(t, fixture.child, fixture.shellHandled, "drain-return continuation")
		requests := fixture.adapter.Requests()
		if len(requests) < 3 || !requestsContain(requests[2:3], "restore-order-job") {
			t.Fatalf("drain-return continuation requests = %d, want request 3 to present the attention armed at drain return", len(requests))
		}
		requireChildAttentionSettled(t, fixture.child, fixture.adapter.Requests, 3)
	})
}

func TestSubagentOwnedJobDrainAcceptsStableSteeringWithoutBlockingNotifications(t *testing.T) {
	t.Parallel()
	fixture := newOwnedJobDrainFixture(t)
	fixture.child.mu.Lock()
	finalizing := fixture.child.finalizing
	running := fixture.child.running
	fixture.child.mu.Unlock()
	if !running || !finalizing {
		t.Fatalf("active drain state = running %v finalizing %v, want running finalization gate", running, finalizing)
	}

	plain := (delegateRuntime{owner: fixture.parent}).send(context.Background(), fixture.result.DelegateID, "plain send during owned-job drain", 0).result
	if plain.Err != nil || plain.Action != "steered" {
		t.Fatalf("plain delegate_send during owned-job drain = %+v, want durable steer", plain)
	}
	second := (delegateRuntime{owner: fixture.parent}).send(context.Background(), fixture.result.DelegateID, "second send during owned-job drain", 0).result
	if second.Err != nil || second.Action != "steered" {
		t.Fatalf("second delegate_send during owned-job drain = %+v, want durable steer", second)
	}
	if queue := fixture.child.sess.SteeringQueueSnapshot(); len(queue) != 0 {
		t.Fatalf("legacy steering queue during stable owned-job drain = %+v, want empty", queue)
	}

	fixture.releaseAndWait(t)
	requests := fixture.adapter.Requests()
	// Both accepted steers and the owned shell's completion notification must be
	// consumed. Their exact order and turn count are NOT pinned (#2796): when no
	// notification is already queued the parked run consumes the steering in its
	// own continuation turn; when the completion has already been queued it
	// rides that same acceptance turn. Either way nothing is lost and the
	// completion is not blocked behind the steering.
	for _, want := range []string{"child shell complete", "plain send during owned-job drain", "second send during owned-job drain"} {
		if !requestsContain(requests[2:], want) {
			t.Fatalf("stable drain/steering requests = count %d, missing %q", len(requests), want)
		}
	}
	rec := loadShellRecord(t, fixture.child.sess.jobManager, fixture.shellJobID)
	if rec.Status != jobstore.StatusCompleted {
		t.Fatalf("child-owned shell record = status %s reason %q, want completed", rec.Status, rec.Reason)
	}
	aggregate := delegateAggregateSnapshot(t, fixture.parent.delegateController, fixture.result.DelegateID)
	if aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeCompleted {
		t.Fatalf("stable delegate aggregate = %#v, want completed outcome", aggregate)
	}
	fixture.child.mu.Lock()
	finalizing = fixture.child.finalizing
	fixture.child.mu.Unlock()
	if finalizing {
		t.Fatal("finalization gate remained set after owned-job drain published terminal state")
	}
}

func TestSubagentDrainReturnHandoffPreservesStableSteeringBeforeTerminalPublication(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		requireDrainReturnHandoffMergesSteering(t, newOwnedJobDrainFixture(t))
	})
}

// TestSubagentDrainReturnHandoffNoPhantomTurnInFinalizationWindow is #243's
// CI flake made deterministic: it holds armFinalizedJob's
// NotifyPending→NotifyDelivered window open across multiple drain recheck
// passes, so the drain loop's own kick → rematerializeDurablePendings provably
// runs against the transiently-NotifyPending shell record with an empty
// in-memory queue. The pre-#237 rematerialize re-enqueued that record, and the
// drain ran a phantom notification turn BEFORE the handoff sends landed — the
// phantom stole the continuation's slot (CI observed 12 provider requests with
// none of the accepted sends in it). With the running-map skip the drain
// cannot see the mid-finalization record at all, and the handoff below must
// merge every accepted send exactly as in the unperturbed test.
func TestSubagentDrainReturnHandoffNoPhantomTurnInFinalizationWindow(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fixture := newOwnedJobDrainFixture(t)
		// Hold the window open until the drain loop's own recheck has provably run
		// rematerializeDurablePendings inside it: windowHeld blocks the
		// finalization goroutine between the NotifyPending append and the
		// NotifyDelivered transition, and the rematerialize-load hook — wired to
		// the drain's 250ms recheck kick — proves the pass happened rather than
		// assuming it from wall time.
		windowHeld := make(chan struct{})
		recheckSawWindow := make(chan struct{})
		releaseWindow := make(chan struct{})
		var releaseOnce sync.Once
		t.Cleanup(func() { releaseOnce.Do(func() { close(releaseWindow) }) })
		var pendingOnce, recheckOnce sync.Once
		fixture.child.sess.jobManager.testOnlyAfterNotifyPendingAppend = func(string) {
			pendingOnce.Do(func() {
				close(windowHeld)
				<-releaseWindow
			})
		}
		fixture.child.sess.jobManager.mu.Lock()
		fixture.child.sess.jobManager.testOnlyAfterRematerializeDurableLoad = func() {
			select {
			case <-windowHeld:
				recheckOnce.Do(func() { close(recheckSawWindow) })
			default:
			}
		}
		fixture.child.sess.jobManager.mu.Unlock()
		go func() {
			select {
			case <-recheckSawWindow:
				releaseOnce.Do(func() { close(releaseWindow) })
			case <-time.After(30 * time.Second): // TRIPWIRE: the drain's 250ms recheck fires rematerialize inside the window within one interval; 30s only fires on a genuine hang.
			}
		}()
		requireDrainReturnHandoffMergesSteering(t, fixture)
	})
}

func requireDrainReturnHandoffMergesSteering(t *testing.T, fixture *ownedJobDrainFixture) {
	t.Helper()
	type handoffResult struct {
		finalizing bool
		running    bool
		resume     sendMessageResult
		plain      sendMessageResult
		second     sendMessageResult
		queue      []SteeringEntry
		pending    int
	}
	handoffDone := make(chan handoffResult, 1)
	var handoffOnce sync.Once
	fixture.drainClock.onDrainStop = func() {
		handoffOnce.Do(func() {
			fixture.child.mu.Lock()
			finalizing := fixture.child.finalizing
			running := fixture.child.running
			fixture.child.mu.Unlock()
			runtime := delegateRuntime{owner: fixture.parent}
			resume := runtime.send(context.Background(), fixture.result.DelegateID, "resume during drain return", 0).result
			plain := runtime.send(context.Background(), fixture.result.DelegateID, "plain send during drain return", 0).result
			second := runtime.send(context.Background(), fixture.result.DelegateID, "second send during drain return", 0).result
			handoffDone <- handoffResult{
				finalizing: finalizing,
				running:    running,
				resume:     resume,
				plain:      plain,
				second:     second,
				queue:      fixture.child.sess.SteeringQueueSnapshot(),
				pending:    fixture.child.sess.peekNotifications(),
			}
		})
	}

	fixture.env.releaseJob()
	var got handoffResult
	select {
	case got = <-handoffDone:
	case <-time.After(30 * time.Second): // TRIPWIRE: real signal from a background goroutine/job; 30s only fires on a genuine hang.
		t.Fatal("subagent did not reach the drain-return handoff")
	}
	if !got.running || !got.finalizing {
		t.Fatalf("drain-return state = running %v finalizing %v, want running finalization gate", got.running, got.finalizing)
	}
	if got.resume.Err != nil || got.resume.Action != "steered" {
		t.Fatalf("first stable send during drain return = %+v, want durable steer", got.resume)
	}
	if got.plain.Err != nil || got.plain.Action != "steered" {
		t.Fatalf("plain delegate_send during drain return = %+v, want durable steer", got.plain)
	}
	if got.second.Err != nil || got.second.Action != "steered" {
		t.Fatalf("second delegate_send during drain return = %+v, want durable steer", got.second)
	}
	if len(got.queue) != 0 {
		t.Fatalf("steering queue after drain-return sends = %+v, want empty", got.queue)
	}
	if got.pending != 0 {
		t.Fatalf("notifications during drain-return sends = %d, want none", got.pending)
	}

	select {
	case <-fixture.runDone:
	case <-time.After(30 * time.Second): // TRIPWIRE: real signal from a background goroutine/job; 30s only fires on a genuine hang.
		t.Fatal("delegate did not publish terminal state after drain return")
	}
	waitForOwnedJobDrainGeneration(t, fixture.child, fixture.shellHandled, "drain-return continuation")
	requests := fixture.adapter.Requests()
	resumeSeen := len(requests) >= 3 && requestsContain(requests[2:3], "resume during drain return")
	plainSeen := len(requests) >= 3 && requestsContain(requests[2:3], "plain send during drain return")
	secondSeen := len(requests) >= 3 && requestsContain(requests[2:3], "second send during drain return")
	if len(requests) != 3 || !resumeSeen || !plainSeen || !secondSeen {
		t.Fatalf("drain-return stable steering requests = count %d resume %t plain %t second %t, want one continuation containing all accepted sends", len(requests), resumeSeen, plainSeen, secondSeen)
	}
	// The continuation consumed the owned shell's completion attention its
	// requests carried, so no attention generation follows to show the
	// model that completion again (#3725).
	requireChildAttentionSettled(t, fixture.child, fixture.adapter.Requests, 3)
}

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
	_, childID, err := decodeRef(result.TranscriptRef)
	if err != nil {
		t.Fatalf("decodeRef(%q): %v", result.TranscriptRef, err)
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
	case <-time.After(30 * time.Second): // TRIPWIRE: real signal from a background goroutine/job; 30s only fires on a genuine hang.
		t.Fatal("stable delegate did not publish its original structured result")
	}
	select {
	case driveErr := <-lateDriveDone:
		if driveErr != nil {
			t.Fatalf("late notification drive: %v", driveErr)
		}
	case <-time.After(30 * time.Second): // TRIPWIRE: real signal from a background goroutine/job; 30s only fires on a genuine hang.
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
		case <-time.After(30 * time.Second): // TRIPWIRE: real signal from a background goroutine/job; 30s only fires on a genuine hang.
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
		case <-time.After(30 * time.Second): // TRIPWIRE: real signal from a background goroutine/job; 30s only fires on a genuine hang.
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
		case <-time.After(30 * time.Second): // TRIPWIRE: real signal from a background goroutine/job; 30s only fires on a genuine hang.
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
		_, childID, err := decodeRef(result.TranscriptRef)
		if err != nil {
			t.Fatalf("decodeRef(%q): %v", result.TranscriptRef, err)
		}
		child := parent.subagents.get(childID)
		if child == nil {
			t.Fatalf("subagent %s not found", childID)
		}
		select {
		case <-env.started:
		case <-time.After(30 * time.Second): // TRIPWIRE: real signal from a background goroutine/job; 30s only fires on a genuine hang.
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
		case <-time.After(30 * time.Second): // TRIPWIRE: real signal from a background goroutine/job; 30s only fires on a genuine hang.
			t.Fatal("stable delegate did not finalize after fatal child run")
		}
		select {
		case <-env.signaled:
		case <-time.After(30 * time.Second): // TRIPWIRE: real signal from a background goroutine/job; 30s only fires on a genuine hang.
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
		case <-time.After(30 * time.Second): // TRIPWIRE: real signal from a background goroutine/job; 30s only fires on a genuine hang.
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
	_, childID, err := decodeRef(result.TranscriptRef)
	if err != nil {
		t.Fatalf("decodeRef(%q): %v", result.TranscriptRef, err)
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
	case <-time.After(30 * time.Second): // TRIPWIRE: real signal from a background goroutine/job; 30s only fires on a genuine hang.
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
	case <-time.After(30 * time.Second): // TRIPWIRE: real signal from a background goroutine/job; 30s only fires on a genuine hang.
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
	_, childID, err := decodeRef(result.TranscriptRef)
	if err != nil {
		t.Fatalf("decodeRef(%q): %v", result.TranscriptRef, err)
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
	case <-time.After(30 * time.Second): // TRIPWIRE: real signal from a background goroutine/job; 30s only fires on a genuine hang.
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
	case <-time.After(30 * time.Second): // TRIPWIRE: real signal from a background goroutine/job; 30s only fires on a genuine hang.
		t.Fatal("automatic notification drive did not launch its owned shell")
	}
	<-enteredFatalDrive
	shellJobID := liveOwnedShellJobID(t, child.sess.jobManager)
	child.sess.jobManager.mu.Lock()
	shellDone := child.sess.jobManager.running[shellJobID].done
	child.sess.jobManager.mu.Unlock()
	releaseFatalDriveOnce.Do(func() { close(releaseFatalDrive) })
	select {
	case <-env.signaled:
	case <-time.After(30 * time.Second): // TRIPWIRE: real signal from a background goroutine/job; 30s only fires on a genuine hang.
		t.Fatal("fatal automatic notification drive did not stop its owned shell")
	}
	select {
	case <-shellDone:
	case <-time.After(30 * time.Second): // TRIPWIRE: real signal from a background goroutine/job; 30s only fires on a genuine hang.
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
	case <-time.After(30 * time.Second): // TRIPWIRE: real signal from a background goroutine/job; 30s only fires on a genuine hang.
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
	case <-time.After(30 * time.Second): // TRIPWIRE: real signal from a background goroutine/job; 30s only fires on a genuine hang.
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
	case <-time.After(30 * time.Second): // TRIPWIRE: real signal from a background goroutine/job; 30s only fires on a genuine hang.
		t.Fatalf("%s did not reach the provider", description)
	}
	child.mu.Lock()
	done := child.done
	child.mu.Unlock()
	select {
	case <-done:
	case <-time.After(30 * time.Second): // TRIPWIRE: real signal from a background goroutine/job; 30s only fires on a genuine hang.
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
	fold, err := readDelegateAttentionFold(child.sess.TranscriptPath(), child.sess.id)
	if err != nil {
		t.Fatalf("fold child attention: %v", err)
	}
	if len(fold.order) == 0 {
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
	pending, err := readPendingDelegateAttention(transcriptPath(f.parent.stateDir, f.parent.id), f.parent.id)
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
	fixture.child.sess.jobManager.mu.Lock()
	ownedShell := fixture.child.sess.jobManager.running[fixture.shellJobID]
	fixture.child.sess.jobManager.mu.Unlock()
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

	terminalSession := newSession(t, withConfig(SessionConfig{}))
	endedAt := time.Unix(1, 0).UTC()
	terminalDone := make(chan struct{})
	close(terminalDone)
	terminal := &subagent{
		id:             terminalSession.ID(),
		sess:           terminalSession,
		status:         SubagentCompleted,
		done:           terminalDone,
		resultConsumed: true,
		endedAt:        &endedAt,
	}
	fixture.parent.subagents.track(terminal)
	fixture.parent.subagents.mu.Lock()
	fixture.parent.subagents.maxRetainedTerminal = 1
	fixture.parent.subagents.mu.Unlock()

	evicted, err := fixture.parent.subagents.reserveSlot()
	if err != nil {
		t.Fatalf("reserveSlot: %v", err)
	}
	if len(evicted) != 1 || evicted[0] != terminal {
		t.Fatalf("evicted = %+v, want only consumed terminal child %s", evicted, terminal.id)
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

	for _, sub := range evicted {
		sub.sess.Close()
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
	case <-time.After(30 * time.Second): // TRIPWIRE: real signal from a background goroutine/job; 30s only fires on a genuine hang.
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
// and snapshots the running map afterwards can straddle a finalization: the load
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
	// NotifyPending and the run still in the running map.
	fixture.env.releaseJob()
	select {
	case <-windowOpen:
	case <-time.After(30 * time.Second): // TRIPWIRE: real signal from a background goroutine/job; 30s only fires on a genuine hang.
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
	case <-time.After(30 * time.Second): // TRIPWIRE: real signal from a background goroutine/job; 30s only fires on a genuine hang.
		t.Fatal("rematerialize pass did not reach its durable-load hook")
	}

	// Let finalization run to completion: NotifyDelivered is appended and the run
	// leaves the running map while the rematerialize pass is still parked.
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
	case <-time.After(30 * time.Second): // TRIPWIRE: real signal from a background goroutine/job; 30s only fires on a genuine hang.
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
// shell's finalization: the run has left the running map (which happens strictly
// after the stable path appends NotifyDelivered) and the durable record reads
// NotifyDelivered.
func waitForOwnedShellFinalized(t *testing.T, jm *jobManager, jobID string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second) // TRIPWIRE: real signal from a background goroutine/job; 30s only fires on a genuine hang.
	for {
		jm.mu.Lock()
		_, live := jm.running[jobID]
		jm.mu.Unlock()
		if !live {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("owned shell %s did not leave the running map after its finalization window was released", jobID)
		}
		time.Sleep(2 * time.Millisecond)
	}
	recs, err := jm.store.Load()
	if err != nil {
		t.Fatalf("load job store after finalization: %v", err)
	}
	rec := recs[jobID]
	if rec == nil || rec.NotifyState != jobstore.NotifyDelivered {
		t.Fatalf("owned shell %s record = %+v, want NotifyDelivered after finalization", jobID, rec)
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
	pending, err := readPendingDelegateAttention(transcriptPath(fixture.parent.stateDir, fixture.parent.id), fixture.parent.id)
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
			_, childID, err := decodeRef(result.TranscriptRef)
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
	_, childID, err := decodeRef(result.TranscriptRef)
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
	_, id, err := decodeRef(result.TranscriptRef)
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
			_, childID, err := decodeRef(result.TranscriptRef)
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
				child.sess.jobManager.mu.Lock()
				shellDone = child.sess.jobManager.running[shellJobID].done
				child.sess.jobManager.mu.Unlock()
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
