package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	"primeradiant.com/evener/agent/internal/transcriptsearch"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

func TestDelegateAttention_StopLeavesBoundAttentionForDiscard(t *testing.T) {
	t.Run("stop wins before acceptance", func(t *testing.T) {
		const (
			sessionID   = "child-dlg_target"
			attentionID = "delegate:delivery-stopped"
		)
		c, runtime, path := newDelegateAttentionAcceptanceHarness(t, sessionID, nil, attentionID)
		if _, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target"); err != nil {
			t.Fatalf("StopSubtree: %v", err)
		}
		if _, err := c.ReserveAttention(runtime, attentionID); !errors.Is(err, errDelegateTargetBusy) {
			t.Fatalf("ReserveAttention after stop = %v, want target busy", err)
		}
		fold, err := attentionfold.Read(path, sessionID)
		if err != nil {
			t.Fatalf("read attention fold: %v", err)
		}
		if pending := fold.PendingIDs(); !reflect.DeepEqual(pending, []string{attentionID}) {
			t.Fatalf("pending attention for stop discard = %#v", pending)
		}
		if c.durable["dlg_target"].NeedsAttention {
			t.Fatal("lifecycle stop failed to fold attention false")
		}
		events, err := c.store.Load()
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if events[len(events)-1].Kind != delegatestore.EventDelegateSubtreeStopRequested {
			t.Fatalf("lifecycle clear appended a separate attention event: %#v", events[len(events)-2:])
		}
	})

	t.Run("stop waits after acceptance admission", func(t *testing.T) {
		const (
			sessionID   = "child-dlg_target"
			attentionID = "delegate:delivery-admitted"
		)
		c, runtime, _ := newDelegateAttentionAcceptanceHarness(t, sessionID, nil, attentionID)
		reservation, err := c.ReserveAttention(runtime, attentionID)
		if err != nil {
			t.Fatalf("ReserveAttention: %v", err)
		}
		if _, err := c.CommitStart(reservation); err != nil {
			t.Fatalf("CommitStart: %v", err)
		}
		if _, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target"); err != nil {
			t.Fatalf("StopSubtree after acceptance: %v", err)
		}
		events, err := c.store.Load()
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		tail := events[len(events)-3:]
		if tail[0].Kind != delegatestore.EventDelegateAttentionQueued ||
			tail[1].Kind != delegatestore.EventDelegateRunStarted ||
			tail[2].Kind != delegatestore.EventDelegateSubtreeStopRequested {
			t.Fatalf("acceptance/stop ordering = %#v", tail)
		}
	})
}

func newDelegateAttentionAcceptanceHarness(t *testing.T, sessionID string, fs afero.Fs, attentionIDs ...string) (*delegateTreeController, *Session, string) {
	t.Helper()
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	path := transcriptPath(c.stateDir, sessionID)
	var writer *transcript.Writer
	var err error
	if fs == nil {
		writer, err = transcript.NewWriter(path, transcript.Header{SessionID: sessionID})
	} else {
		writer, err = transcript.NewWriterWithFS(fs, path, transcript.Header{SessionID: sessionID})
	}
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	for _, attentionID := range attentionIDs {
		attention := schema.NewTurn(schema.TurnSteering, llm.User("durable attention "+attentionID))
		attention.AttentionID = attentionID
		if _, err := writer.Record(attention, transcript.RecordOptions{Door: transcript.DoorDurable}); err != nil {
			t.Fatalf("append attention %q: %v", attentionID, err)
		}
	}
	runtime := &Session{id: sessionID, stateDir: c.stateDir, delegateController: c}
	runtime.attachTranscript(writer, nil)
	c.mu.Lock()
	if _, err := c.appendLocked(delegatestore.Event{
		Kind:       delegatestore.EventDelegateAttentionChanged,
		DelegateID: "dlg_target",
		AttentionChanged: &delegatestore.DelegateAttentionChanged{
			NeedsAttention: true,
		},
	}); err != nil {
		c.mu.Unlock()
		t.Fatalf("append attention projection: %v", err)
	}
	c.live["dlg_target"] = &delegateLiveState{runtime: runtime}
	for _, attentionID := range attentionIDs {
		c.noteDelegateAttentionLockedForTest("dlg_target", attentionID)
	}
	c.mu.Unlock()
	return c, runtime, path
}

func attachDelegateAttentionTranscriptForTest(t *testing.T, c *delegateTreeController, runtime *Session, delegateID, attentionID string) {
	t.Helper()
	c.mu.Lock()
	aggregate := c.durable[delegateID]
	c.mu.Unlock()
	if aggregate == nil {
		t.Fatalf("delegate %q is absent", delegateID)
	}
	sessionID := aggregate.Descriptor.ChildSessionID
	path := transcriptPath(c.stateDir, sessionID)
	writer, err := transcript.NewWriter(path, transcript.Header{SessionID: sessionID})
	if err != nil {
		t.Fatalf("create attention transcript: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	runtime.id = sessionID
	runtime.stateDir = c.stateDir
	runtime.delegateController = c
	runtime.owningDelegateID = delegateID
	runtime.attachTranscript(writer, nil)
	turn := schema.NewTurn(schema.TurnSteering, llm.User("attention "+attentionID))
	turn.AttentionID = attentionID
	if _, err := writer.Record(turn, transcript.RecordOptions{Door: transcript.DoorDurable}); err != nil {
		t.Fatalf("append attention: %v", err)
	}
	c.noteDelegateAttention(delegateID, attentionID)
}

// An arm that meets a start reservation must not deadlock against it: the
// arm waits for the reservation to settle, then publishes its own committed
// queue event and raises the delegate's projection. The start itself leaves
// the row queued; only a settled request that presents it consumes it.
func TestDelegateAttention_ArmWaitsForStartReservationWithoutDeadlock(t *testing.T) {
	const (
		sessionID   = "child-dlg_target"
		delegateID  = "dlg_target"
		attentionID = "interleaved-attention"
	)
	c, runtime, _ := newDelegateAttentionAcceptanceHarness(t, sessionID, nil, attentionID)
	runtime.owningDelegateID = delegateID
	reservation, err := c.ReserveAttention(runtime, attentionID)
	if err != nil {
		t.Fatalf("ReserveAttention: %v", err)
	}

	armDone := make(chan error, 1)
	go func() { armDone <- runtime.armDelegateAttentionOnce(attentionID) }()
	consumeDone := make(chan error, 1)
	go func() {
		_, err := c.CommitStart(reservation)
		consumeDone <- err
	}()
	timeout := time.NewTimer(2 * time.Second)
	defer timeout.Stop()
	select {
	case err := <-consumeDone:
		if err != nil {
			t.Fatalf("commit attention: %v", err)
		}
	case <-timeout.C:
		t.Fatal("attention commit remained blocked behind its own arm")
	}
	select {
	case err := <-armDone:
		if err != nil {
			t.Fatalf("arm attention: %v", err)
		}
	case <-timeout.C:
		t.Fatal("arm attention remained blocked on an accepted reservation")
	}

	rows := pendingAttentionRowsForTest(t, c, delegateID)
	if len(rows) != 1 || rows[0].AttentionID != attentionID || rows[0].HeldThrough != 0 {
		t.Fatalf("pending rows after the arm = %#v, want the unheld committed row", rows)
	}
	if !needsAttentionForTest(t, c, delegateID) {
		t.Fatal("the arm's committed queue event did not raise NeedsAttention")
	}
}

func TestDelegateAttention_RecoveryStopWaitsForOldRunnerBeforeReuse(t *testing.T) {
	providerEntered := make(chan struct{})
	releaseProvider := make(chan struct{})
	successorEntered := make(chan struct{})
	releaseSuccessor := make(chan struct{})
	var releaseProviderOnce sync.Once
	var releaseSuccessorOnce sync.Once
	t.Cleanup(func() {
		releaseProviderOnce.Do(func() { close(releaseProvider) })
		releaseSuccessorOnce.Do(func() { close(releaseSuccessor) })
	})

	fixture := newColdDelegateFixture(t, "")
	adapter := newFakeErrAdapter("openai", []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			close(providerEntered)
			<-releaseProvider
			return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 403, "terminal provider failure", nil, nil)
		},
		func(llm.Request) (llm.Response, error) {
			close(successorEntered)
			<-releaseSuccessor
			return agenttest.FinalResponse("successor completed after recovery"), nil
		},
	})
	client := llm.NewClient()
	client.Register(adapter)
	fixture.client = client
	root := restoreSupervisionRoot(t, fixture, nil)
	started := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "start recovery-fenced run", 0)
	if started.result.Err != nil {
		t.Fatalf("start stable delegate: %v", started.result.Err)
	}
	<-providerEntered
	child := root.subagents.get(fixture.childID)
	if child == nil || child.sess == nil {
		t.Fatalf("stable child %q was not tracked", fixture.childID)
	}
	child.mu.Lock()
	oldDone := child.done
	child.mu.Unlock()

	finalStatePublished := make(chan struct{})
	releaseFinalizer := make(chan struct{})
	var releaseFinalizerOnce sync.Once
	t.Cleanup(func() { releaseFinalizerOnce.Do(func() { close(releaseFinalizer) }) })
	recoveryErr := make(chan error, 1)
	updateSessionTestConfig(child.sess, func(cfg *testConfig) {
		cfg.subagentAfterFinalStatePublish = func(*subagent) {
			controller := root.delegateController
			lease := delegateLease{delegateID: fixture.delegateID, generation: 1}
			controller.mu.Lock()
			var claim *delegateSettlementClaim
			for _, candidate := range controller.settlementClaims {
				if candidate != nil && candidate.lease == lease {
					claim = candidate
					break
				}
			}
			controller.mu.Unlock()
			if claim == nil {
				recoveryErr <- errors.New("terminal runner published without its exact settlement claim")
			} else {
				recoveryErr <- controller.RequireFinalizationRecovery(claim)
			}
			close(finalStatePublished)
			<-releaseFinalizer
		}
	})
	releaseProviderOnce.Do(func() { close(releaseProvider) })
	<-finalStatePublished
	if err := <-recoveryErr; err != nil {
		t.Fatalf("latch exact finalization recovery: %v", err)
	}

	controller := root.delegateController
	stopResult, cancelPlan, stopPlans, err := controller.StopSubtree(rootDelegateActor(root.delegateRootSessionID), fixture.delegateID)
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	executeDelegateCancelPlan(cancelPlan)
	if err := root.executeDelegateMutationPlans(stopPlans); err != nil {
		t.Fatalf("execute stop plans: %v", err)
	}
	for i := range 2 {
		evidence, err := collectDelegateReconcileEvidence(fixture.stateDir, controller.ReconcileRequirements())
		if err != nil {
			t.Fatalf("collect recovery evidence %d: %v", i, err)
		}
		plans, err := controller.Reconcile(evidence)
		if err != nil {
			t.Fatalf("reconcile paused recovery runner %d: %v", i, err)
		}
		if err := root.executeDelegateMutationPlans(plans); err != nil {
			t.Fatalf("execute paused recovery plans %d: %v", i, err)
		}
	}
	controller.mu.Lock()
	aggregate := controller.durable[fixture.delegateID]
	stop := controller.stop
	controller.mu.Unlock()
	if aggregate == nil || !aggregate.CurrentRunOpen {
		t.Fatalf("recovery stop released generation before its old runner quiesced: %#v", aggregate)
	}
	select {
	case <-stopResult.done:
		t.Fatal("recovery stop completed before its old runner quiesced")
	default:
	}
	if stop == nil {
		t.Fatal("recovery stop disappeared while its old runner was paused")
	}

	for {
		select {
		case <-stop.progress:
			continue
		default:
			goto progressDrained
		}
	}

progressDrained:
	releaseFinalizerOnce.Do(func() { close(releaseFinalizer) })
	<-oldDone
	<-stop.progress
	updateSessionTestConfig(child.sess, func(cfg *testConfig) {
		cfg.subagentAfterFinalStatePublish = nil
	})
	for i := range 2 {
		evidence, err := collectDelegateReconcileEvidence(fixture.stateDir, controller.ReconcileRequirements())
		if err != nil {
			t.Fatalf("collect quiesced recovery evidence %d: %v", i, err)
		}
		plans, err := controller.Reconcile(evidence)
		if err != nil {
			t.Fatalf("reconcile quiesced recovery runner %d: %v", i, err)
		}
		if err := root.executeDelegateMutationPlans(plans); err != nil {
			t.Fatalf("execute quiesced recovery plans %d: %v", i, err)
		}
	}
	select {
	case <-stopResult.done:
	default:
		t.Fatal("recovery stop remained pending after its old runner quiesced")
	}

	continued := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "start successor after recovery", 0)
	if continued.result.Err != nil || continued.result.Action != "started" {
		t.Fatalf("start successor after recovery = %#v", continued.result)
	}
	<-successorEntered
	successor := root.subagents.get(fixture.childID)
	if successor != child {
		t.Fatalf("successor runtime = %p, want retained runtime %p", successor, child)
	}
	successor.mu.Lock()
	successorDone := successor.done
	successor.mu.Unlock()
	select {
	case <-successorDone:
		t.Fatal("old recovery runner prematurely closed the successor completion channel")
	default:
	}
	releaseSuccessorOnce.Do(func() { close(releaseSuccessor) })
	<-successorDone
}

func TestDelegateAttention_StabilizationRetryPreservesFailedBarrier(t *testing.T) {
	stateDir := t.TempDir()
	const (
		sessionID   = "stabilization-retry"
		attentionID = "attention-stabilization-retry"
	)
	fs := newAttentionAmbiguousSyncFS()
	path := transcriptPath(stateDir, sessionID)
	writer, err := transcript.NewWriterWithFS(fs, path, transcript.Header{SessionID: sessionID})
	if err != nil {
		t.Fatalf("create transcript: %v", err)
	}
	runtime := &Session{id: sessionID, stateDir: stateDir}
	runtime.attachTranscript(writer, nil)
	t.Cleanup(func() { _ = runtime.closeAttachedTranscript() })
	attention := schema.NewTurn(schema.TurnSteering, llm.User("pending attention"))
	attention.AttentionID = attentionID
	if _, err := writer.Record(attention, transcript.RecordOptions{Door: transcript.DoorDurable}); err != nil {
		t.Fatalf("append attention: %v", err)
	}
	fs.failNextAmbiguousDurability(3)
	if err := runtime.resolveAttentionDurably([]string{attentionID}, attentionfold.Consumed); err == nil {
		t.Fatal("ambiguous resolution unexpectedly succeeded")
	}
	openCalls := 0
	runtime.cfg.testOnly.delegateAttentionOpenWriter = func(path, expectedSessionID string) (*transcript.Writer, []transcript.Entry, error) {
		openCalls++
		if openCalls == 1 {
			return nil, nil, errors.New("injected stabilization reopen failure")
		}
		return transcript.OpenWriterForSessionWithFS(fs, path, expectedSessionID)
	}
	if err := runtime.stabilizeAttentionForStop(attentionID); err == nil {
		t.Fatal("first stabilization unexpectedly survived injected reopen failure")
	}
	if err := runtime.stabilizeAttentionForStop(attentionID); err == nil {
		t.Fatal("stabilization retry accepted the readable marker without retrying the failed durability barrier")
	}
	if err := runtime.stabilizeAttentionForStop(attentionID); err != nil {
		t.Fatalf("stabilization after recovered barrier: %v", err)
	}
	if got := fs.successfulSyncsAfterFailure(); got == 0 {
		t.Fatal("stabilization retry established no successful transcript barrier")
	}
}

func TestDelegateAttention_RecoveryRetainedRuntimePreservesFailedToolCount(t *testing.T) {
	stateDir := t.TempDir()
	const (
		sessionID   = "stabilization-failure-count"
		attentionID = "attention-failure-count"
	)
	fs := newAttentionAmbiguousSyncFS()
	path := transcriptPath(stateDir, sessionID)
	writer, err := transcript.NewWriterWithFS(fs, path, transcript.Header{SessionID: sessionID})
	if err != nil {
		t.Fatalf("create transcript: %v", err)
	}
	writer.SyncInterval = time.Hour
	writer.TrackFailures(nil, 0)
	runtime := &Session{id: sessionID, stateDir: stateDir}
	runtime.attachTranscript(writer, nil)
	t.Cleanup(func() { _ = runtime.closeAttachedTranscript() })
	failed := schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("failed-call-1", "probe", "failed", true))
	if _, err := writer.Record(failed, transcript.RecordOptions{Door: transcript.DoorDurable}); err != nil {
		t.Fatalf("append first failed result: %v", err)
	}
	attention := schema.NewTurn(schema.TurnSteering, llm.User("pending attention"))
	attention.AttentionID = attentionID
	if _, err := writer.Record(attention, transcript.RecordOptions{Door: transcript.DoorDurable}); err != nil {
		t.Fatalf("append attention: %v", err)
	}
	fs.failNextResolutionDurability()
	if err := runtime.resolveAttentionDurably([]string{attentionID}, attentionfold.Consumed); err == nil {
		t.Fatal("ambiguous resolution unexpectedly succeeded")
	}
	runtime.cfg.testOnly.delegateAttentionOpenWriter = func(path, expectedSessionID string) (*transcript.Writer, []transcript.Entry, error) {
		return transcript.OpenWriterForSessionWithFS(fs, path, expectedSessionID)
	}
	if err := runtime.stabilizeAttentionForStop(attentionID); err != nil {
		t.Fatalf("stabilize attention: %v", err)
	}
	if got, measured := runtime.FailedToolCallsSnapshot(); !measured || got != 1 {
		t.Fatalf("failed-tool count after stabilization = %d measured=%v, want 1 true", got, measured)
	}
	syncsBeforeAppend := fs.successfulSyncsAfterFailure()
	failed = schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("failed-call-2", "probe", "failed again", true))
	if err := runtime.writeTranscript(failed); err != nil {
		t.Fatalf("append retained-runtime failed result: %v", err)
	}
	if got := fs.successfulSyncsAfterFailure(); got != syncsBeforeAppend {
		t.Fatalf("retained writer lost sync interval: successful syncs %d -> %d", syncsBeforeAppend, got)
	}
	if got, measured := runtime.FailedToolCallsSnapshot(); !measured || got != 2 {
		t.Fatalf("failed-tool count after retained-runtime append = %d measured=%v, want 2 true", got, measured)
	}
}

func TestDelegateAttention_ColdNotificationRetryReestablishesDurabilityBeforeSourceAck(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	const (
		sessionID   = "cold-notification-durability"
		attentionID = "delegate:delivery-durability"
	)
	path := transcriptPath(stateDir, sessionID)
	fs := newAttentionAmbiguousSyncFS()
	writer, err := transcript.NewWriterWithFS(fs, path, transcript.Header{SessionID: sessionID})
	if err != nil {
		t.Fatalf("create transcript: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close initial transcript: %v", err)
	}
	open := func(path, expectedSessionID string) (*transcript.Writer, []transcript.Entry, error) {
		return transcript.OpenWriterForSessionWithFS(fs, path, expectedSessionID)
	}

	receiver := coldDelegateDeliveryReceiver{stateDir: stateDir, transcriptRef: "local:" + sessionID, open: open, now: func() time.Time { return time.Unix(100, 0) }}
	fs.failNextAmbiguousDurability(2)
	if _, err := receiver.appendDelegateNotificationDurably(attentionID, "durable packet"); err == nil {
		t.Fatal("ambiguous cold notification append unexpectedly succeeded")
	}
	fold, err := attentionfold.Read(path, sessionID)
	if err != nil {
		t.Fatalf("read ambiguous notification: %v", err)
	}
	if _, visible := fold.Content[attentionID]; !visible {
		t.Fatal("fault fixture did not leave the notification readable")
	}
	if _, err := receiver.appendDelegateNotificationDurably(attentionID, "durable packet"); err != nil {
		t.Fatalf("retry existing cold notification: %v", err)
	}
	if got := fs.successfulSyncsAfterFailure(); got == 0 {
		t.Fatal("existing cold notification was accepted without a renewed durability barrier")
	}
}

func TestDelegateAttention_ColdCallerCommitRequiresRenewedDurabilityBeforeSourceAck(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	seedDelegateControllerDelivery(t, c, "dlg_target")
	plans := c.ReplayDeliveries()
	if len(plans) != 1 {
		t.Fatalf("ReplayDeliveries = %#v", plans)
	}

	fs := newAttentionAmbiguousSyncFS()
	path := transcriptPath(c.stateDir, "root-session")
	writer, err := transcript.NewWriterWithFS(fs, path, transcript.Header{SessionID: "root-session"})
	if err != nil {
		t.Fatalf("create caller transcript: %v", err)
	}
	commit := schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("delegate-call", "delegate_send", "done", false))
	commit.DelegateDeliveryCommits = []schema.DelegateDeliveryCommit{{ToolCallID: "delegate-call", DeliveryID: plans[0].deliveryID}}
	fs.failNextAmbiguousDurability(3)
	// The commit's whole line lands but its fsync fails: a record, so
	// DoorDurable returns nil, tracked as dirty debt (not poison — the writer
	// stays usable). Durability is unestablished, and the cold replay below is
	// what must not source-ack until a renewed barrier confirms it; Close's own
	// flush fails too, surfacing the unsynced debt.
	if _, err := writer.Record(commit, transcript.RecordOptions{Door: transcript.DoorDurable}); err != nil {
		t.Fatalf("ambiguous caller commit append error = %v, want nil: the whole line is a record", err)
	}
	if writer.Poisoned() {
		t.Fatal("a retained whole line poisoned the writer; retained is debt the next fsync settles")
	}
	if err := writer.Close(); err == nil {
		t.Fatal("ambiguous caller commit close unexpectedly succeeded")
	}
	c.attentionOpen = func(path, expectedSessionID string) (*transcript.Writer, []transcript.Entry, error) {
		return transcript.OpenWriterForSessionWithFS(fs, path, expectedSessionID)
	}

	if _, err := prepareColdDelegateDeliveryReplay(c, plans); err == nil {
		t.Fatal("cold replay acknowledged a readable caller commit without a renewed durability barrier")
	}
	c.mu.Lock()
	remaining := len(c.durable["dlg_target"].PendingDeliveries)
	c.mu.Unlock()
	if remaining != 1 {
		t.Fatalf("failed caller-commit barrier acknowledged source head: remaining=%d", remaining)
	}
	if pending, err := prepareColdDelegateDeliveryReplay(c, plans); err != nil || len(pending) != 0 {
		t.Fatalf("retry caller-commit barrier = pending %#v err %v", pending, err)
	}
	if got := fs.successfulSyncsAfterFailure(); got == 0 {
		t.Fatal("caller commit source ack had no successful renewed durability barrier")
	}
}

func TestDelegateAttention_LiveNotificationRetryReestablishesDurabilityBeforeSourceAck(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	seedDelegateControllerDelivery(t, c, "dlg_target")
	fs := newAttentionAmbiguousSyncFS()
	path := transcriptPath(c.stateDir, "root-session")
	writer, err := transcript.NewWriterWithFS(fs, path, transcript.Header{SessionID: "root-session"})
	if err != nil {
		t.Fatalf("create root transcript: %v", err)
	}
	root := &Session{id: "root-session", stateDir: c.stateDir, delegateController: c}
	root.cfg.testOnly.delegateAttentionOpenWriter = func(path, expectedSessionID string) (*transcript.Writer, []transcript.Entry, error) {
		return transcript.OpenWriterForSessionWithFS(fs, path, expectedSessionID)
	}
	root.attachTranscript(writer, nil)
	c.rootRuntime = root
	t.Cleanup(func() { _ = root.attachedTranscript().Close() })

	plans := c.ReplayDeliveries()
	if len(plans) != 1 {
		t.Fatalf("ReplayDeliveries = %#v", plans)
	}
	fs.failNextAmbiguousDurability(3)
	if _, err := deliverDelegatePacket(plans[0], root); err == nil {
		t.Fatal("ambiguous live notification append unexpectedly succeeded")
	}
	plans = c.ReplayDeliveries()
	if len(plans) != 1 {
		t.Fatalf("ReplayDeliveries after ambiguous append = %#v", plans)
	}
	if _, err := deliverDelegatePacket(plans[0], root); err == nil {
		t.Fatal("live retry source-acked readable notification without renewing the failed durability barrier")
	}
	c.mu.Lock()
	remaining := len(c.durable["dlg_target"].PendingDeliveries)
	c.mu.Unlock()
	if remaining != 1 {
		t.Fatalf("failed live barrier acknowledged source head: remaining=%d", remaining)
	}
	plans = c.ReplayDeliveries()
	if len(plans) != 1 {
		t.Fatalf("ReplayDeliveries after failed barrier = %#v", plans)
	}
	if _, err := deliverDelegatePacket(plans[0], root); err != nil {
		t.Fatalf("live notification retry after recovered barrier: %v", err)
	}
	c.mu.Lock()
	remaining = len(c.durable["dlg_target"].PendingDeliveries)
	c.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("live notification remained pending after recovered barrier: %d", remaining)
	}
	if err := root.writeTranscriptDurable(schema.NewTurn(schema.TurnUserInput, llm.User("ordinary turn after recovery"))); err != nil {
		t.Fatalf("append ordinary turn after recovery: %v", err)
	}
	entries := readAttentionTranscriptEntries(t, path)
	for i, entry := range entries {
		if entry.Seq != i {
			t.Fatalf("entry %d sequence after live recovery = %d, want %d", i, entry.Seq, i)
		}
	}
}

func TestDelegateAttention_LiveResolutionRetryReestablishesDurabilityBeforeSettlement(t *testing.T) {
	stateDir := t.TempDir()
	const (
		sessionID   = "live-resolution-durability"
		attentionID = "attention-live-resolution"
	)
	fs := newAttentionAmbiguousSyncFS()
	path := transcriptPath(stateDir, sessionID)
	writer, err := transcript.NewWriterWithFS(fs, path, transcript.Header{SessionID: sessionID})
	if err != nil {
		t.Fatalf("create transcript: %v", err)
	}
	runtime := &Session{id: sessionID, stateDir: stateDir}
	runtime.cfg.testOnly.delegateAttentionOpenWriter = func(path, expectedSessionID string) (*transcript.Writer, []transcript.Entry, error) {
		return transcript.OpenWriterForSessionWithFS(fs, path, expectedSessionID)
	}
	runtime.attachTranscript(writer, nil)
	t.Cleanup(func() { _ = runtime.attachedTranscript().Close() })
	attention := schema.NewTurn(schema.TurnSteering, llm.User("pending attention"))
	attention.AttentionID = attentionID
	if _, err := writer.Record(attention, transcript.RecordOptions{Door: transcript.DoorDurable}); err != nil {
		t.Fatalf("append attention: %v", err)
	}
	fs.failNextAmbiguousDurability(3)
	if err := runtime.resolveAttentionDurably([]string{attentionID}, attentionfold.Consumed); err == nil {
		t.Fatal("ambiguous live resolution unexpectedly succeeded")
	}
	if err := runtime.resolveAttentionDurably([]string{attentionID}, attentionfold.Consumed); err == nil {
		t.Fatal("live resolution retry accepted readable marker without renewing the failed durability barrier")
	}
	if err := runtime.resolveAttentionDurably([]string{attentionID}, attentionfold.Consumed); err != nil {
		t.Fatalf("live resolution after recovered barrier: %v", err)
	}
	if got := fs.successfulSyncsAfterFailure(); got == 0 {
		t.Fatal("live resolution settlement had no successful renewed barrier")
	}
}

func TestDelegateAttention_ResolutionMarkerDoesNotSplitToolCallAndResult(t *testing.T) {
	t.Parallel()
	const callID = "call-with-resolution"
	for _, test := range []struct {
		name           string
		preserveRecent int
	}{
		{name: "cutoff on result", preserveRecent: 2},
		{name: "cutoff on resolution", preserveRecent: 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			attention := schema.NewTurn(schema.TurnSteering, llm.User("delegate completed"))
			attention.AttentionID = "delegate:delivery-1"
			history := []schema.Turn{
				schema.NewTurn(schema.TurnUserInput, llm.User("task")),
				schema.NewTurn(schema.TurnAssistant, llm.Assistant("earlier")),
				attention,
				schema.NewTurn(schema.TurnAssistant, delegateAttentionToolCall(callID)),
				delegateAttentionResolutionTurn(attention.AttentionID, attentionfold.Consumed),
				schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed(callID, "probe", "real result", false)),
				schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent")),
			}
			manager := contextmgr.NewManager(NewOpenAIProfile("gpt-5.2"), nil, newAuxCaller(nil))
			manager.PreserveRecentTurns = test.preserveRecent
			manager.ForceCompact(context.Background(), &history, "", func(events.EventKind, events.EventData) {})

			messages := replay.Expand(history, replay.Scope{})
			callIndex, resultIndex, resultCount := -1, -1, 0
			for i, message := range messages {
				if message.Text() == "Attention resolved." {
					t.Fatalf("resolution marker reached provider history: %#v", messages)
				}
				for _, part := range message.Content {
					if part.ToolCall != nil && part.ToolCall.ID == callID {
						callIndex = i
					}
					if part.ToolResult != nil && part.ToolResult.ToolCallID == callID {
						resultIndex = i
						resultCount++
						if part.ToolResult.IsError || part.ToolResult.Content != "real result" {
							t.Fatalf("projected tool result = %#v, want real non-error result", part.ToolResult)
						}
					}
				}
			}
			if callIndex < 0 || resultIndex != callIndex+1 || resultCount != 1 {
				t.Fatalf("projected exchange call=%d result=%d count=%d; messages=%#v", callIndex, resultIndex, resultCount, messages)
			}
		})
	}
}

// attentionFindSnippets runs find_session_transcripts over stateDir with
// sessionID as the live session and returns that session's snippets, plus
// whether the content scan opened a transcript at all.
func attentionFindSnippets(t *testing.T, stateDir, sessionID, query string) (snips []transcriptsearch.Snippet, opened bool) {
	t.Helper()
	env, err := transcriptsearch.Find(t.Context(), stateDir, sessionID, nil, transcriptsearch.Request{Query: query, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if env.Scanned != nil && *env.Scanned > 0 {
		opened = true
	}
	for _, m := range env.Matches {
		if m.IsCurrent {
			snips = m.Snippets
		}
	}
	return snips, opened
}

// attentionSeedTranscript seeds turns and saves the SessionMeta that
// find_session_transcripts discovers sessions by (a transcript alone is
// invisible to the tool).
func attentionSeedTranscript(t *testing.T, stateDir, sessionID string, turns ...schema.Turn) {
	t.Helper()
	transcripttest.SeedTranscript(t, stateDir, schema.SessionMeta{ID: sessionID}, turns...)
	if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{ID: sessionID}); err != nil {
		t.Fatalf("save session meta %s: %v", sessionID, err)
	}
}

func TestDelegateAttention_PublicTranscriptReadsExcludePrivateResolutionMetadata(t *testing.T) {
	stateDir := t.TempDir()
	// find_session_transcripts lists only sessions whose id passes
	// identifier.ValidateSessionID, so the fixture ids must be real ones.
	sessionID := identifier.MustNewSessionID()
	const (
		attentionID = "private-attention-correlation"
		deliveryID  = "private-delivery-correlation"
		callID      = "public-tool-call"
	)
	path := transcriptPath(stateDir, sessionID)
	attentionContent, err := delegateNotificationContent(delegateDeliveryPlan{
		delegateID: "dlg_public_source",
		deliveryID: deliveryID,
		packet:     delegateControllerReportedPacket("visible attention content"),
	})
	if err != nil {
		t.Fatalf("render delegate notification: %v", err)
	}
	attention := schema.NewTurn(schema.TurnSteering, llm.User(attentionContent))
	attention.AttentionID = attentionID
	turns := []schema.Turn{
		attention,
		schema.NewTurn(schema.TurnAssistant, delegateAttentionToolCall(callID)),
		delegateAttentionResolutionTurn(attentionID, attentionfold.Consumed),
	}
	results := schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed(callID, "probe", "visible result", false))
	results.DelegateDeliveryCommits = []schema.DelegateDeliveryCommit{{ToolCallID: callID, DeliveryID: deliveryID}}
	turns = append(turns, results)
	attentionSeedTranscript(t, stateDir, sessionID, turns...)

	raw, err := transcriptview.ReadRaw(context.Background(), path, "", "local:"+sessionID, transcriptview.RawOptions{})
	if err != nil {
		t.Fatalf("read raw transcript: %v", err)
	}
	pin := 1
	expanded, err := transcriptview.ReadMarkdownPage(context.Background(), path, "", "local:"+sessionID, schema.SessionMeta{}, transcriptview.MarkdownOptions{
		ExpandTurn: &pin,
		MaxBytes:   transcriptview.MaxExpansionBytes,
	})
	if err != nil {
		t.Fatalf("expand transcript turn: %v", err)
	}
	if expanded.Expansion == nil {
		t.Fatalf("expanded transcript = %#v", expanded)
	}
	outline, err := transcriptview.ReadOutline(context.Background(), path, "", "local:"+sessionID, transcriptview.OutlineOptions{})
	if err != nil {
		t.Fatalf("read transcript outline: %v", err)
	}
	for surface, content := range map[string]string{
		"jsonl":       raw.Content,
		"markdown":    expanded.Content,
		"expand_turn": expanded.Expansion.Data,
		"outline":     outline.Content,
	} {
		for _, private := range []string{attentionID, deliveryID, "Attention resolved.", "attention_resolution", "ATTENTION_RESOLUTION", "delegate_delivery_commits"} {
			if strings.Contains(content, private) {
				t.Fatalf("%s leaked private resolution metadata %q: %s", surface, private, content)
			}
		}
		if surface == "outline" {
			continue
		}
		visibleContent := []string{"visible result"}
		if surface != "markdown" {
			visibleContent = append(visibleContent, callID)
		}
		for _, visible := range visibleContent {
			if !strings.Contains(content, visible) {
				t.Fatalf("%s dropped public tool-round content %q: %s", surface, visible, content)
			}
		}
	}
	providerHistory := replay.Expand(turns, replay.Scope{})
	providerJSON, err := json.Marshal(providerHistory)
	if err != nil {
		t.Fatalf("marshal provider history: %v", err)
	}
	if strings.Contains(string(providerJSON), deliveryID) {
		t.Fatalf("provider history leaked private delivery ID %q: %s", deliveryID, providerJSON)
	}
	if !strings.Contains(string(providerJSON), "visible attention content") {
		t.Fatalf("provider history dropped delegate packet content: %s", providerJSON)
	}

	privateSnippets, opened := attentionFindSnippets(t, stateDir, sessionID, "Attention resolved.")
	if !opened {
		t.Fatal("find_session_transcripts content scan did not open the real transcript")
	}
	if len(privateSnippets) != 0 {
		t.Fatalf("find_session_transcripts exposed the private resolution marker: %#v", privateSnippets)
	}
	visibleSnippets, opened := attentionFindSnippets(t, stateDir, sessionID, "visible result")
	if !opened || len(visibleSnippets) != 1 || visibleSnippets[0].Seq != 1 {
		t.Fatalf("find_session_transcripts visible tool-result query = opened %v, snippets %#v", opened, visibleSnippets)
	}

	rawWindow, err := transcriptview.ReadRaw(context.Background(), path, "", "local:"+sessionID, transcriptview.RawOptions{Range: "last:2"})
	if err != nil {
		t.Fatalf("read ranged raw transcript: %v", err)
	}
	windowLines := strings.Split(strings.TrimSpace(rawWindow.Content), "\n")
	windowKinds := make([]schema.TurnKind, 0, len(windowLines)-1)
	for _, line := range windowLines[1:] {
		entry, err := transcript.DecodeEntry([]byte(line))
		if err != nil {
			t.Fatalf("decode ranged public entry: %v", err)
		}
		windowKinds = append(windowKinds, entry.Turn.Kind)
	}
	if want := []schema.TurnKind{schema.TurnAssistant, schema.TurnToolResults}; !reflect.DeepEqual(windowKinds, want) {
		t.Fatalf("ranged public JSONL kinds = %#v, want %#v", windowKinds, want)
	}

	markdownWindow, err := transcriptview.ReadMarkdownPage(context.Background(), path, "", "local:"+sessionID, schema.SessionMeta{}, transcriptview.MarkdownOptions{Range: "last:2"})
	if err != nil {
		t.Fatalf("read ranged markdown transcript: %v", err)
	}
	if !strings.Contains(markdownWindow.Content, "## Turn 1 — Assistant") || !strings.Contains(markdownWindow.Content, "visible result") || strings.Contains(markdownWindow.Content, "Tool results without a shown call") {
		t.Fatalf("ranged markdown split the public tool round: %s", markdownWindow.Content)
	}

	outlineWindow, err := transcriptview.ReadOutline(context.Background(), path, "", "local:"+sessionID, transcriptview.OutlineOptions{Range: "last:2"})
	if err != nil {
		t.Fatalf("read ranged outline transcript: %v", err)
	}
	if !strings.Contains(outlineWindow.Content, "1 · Assistant · probe") {
		t.Fatalf("ranged outline split the public tool round: %s", outlineWindow.Content)
	}

	findSessionID := identifier.MustNewSessionID()
	findPath := transcriptPath(stateDir, findSessionID)
	findAttention := schema.NewTurn(schema.TurnSteering, llm.User("search preface"))
	findAttention.AttentionID = "private-find-attention"
	attentionSeedTranscript(t, stateDir, findSessionID,
		findAttention,
		delegateAttentionResolutionTurn(findAttention.AttentionID, attentionfold.Consumed),
		delegateAttentionResolutionTurn(findAttention.AttentionID, attentionfold.Consumed),
		schema.NewTurn(schema.TurnUserInput, llm.User("later public match")),
	)
	findSnippets, opened := attentionFindSnippets(t, stateDir, findSessionID, "later public match")
	if !opened || len(findSnippets) != 1 || findSnippets[0].Seq != 1 {
		t.Fatalf("public find sequence = opened %v snippets %#v, want public seq 1", opened, findSnippets)
	}
	findPin := findSnippets[0].Seq
	findExpansion, err := transcriptview.ReadMarkdownPage(context.Background(), findPath, "", "local:"+findSessionID, schema.SessionMeta{}, transcriptview.MarkdownOptions{
		ExpandTurn: &findPin,
		MaxBytes:   transcriptview.MaxExpansionBytes,
	})
	if err != nil {
		t.Fatalf("expand public find sequence: %v", err)
	}
	if findExpansion.Expansion == nil || !strings.Contains(findExpansion.Expansion.Data, "later public match") {
		t.Fatalf("public find sequence expanded the wrong turn: %#v", findExpansion.Expansion)
	}
}

func TestDelegateAttention_PublicJSONLPreservesExactToolResultNumbers(t *testing.T) {
	stateDir := t.TempDir()
	const (
		sessionID = "public-exact-number"
		callID    = "large-number-call"
		largeID   = uint64(9007199254740993)
	)
	path := transcriptPath(stateDir, sessionID)
	transcripttest.SeedTranscript(t, stateDir, schema.SessionMeta{ID: sessionID},
		schema.NewTurn(schema.TurnAssistant, delegateAttentionToolCall(callID)),
		schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed(callID, "probe", map[string]any{"id": largeID}, false)),
	)

	raw, err := transcriptview.ReadRaw(context.Background(), path, "", "local:"+sessionID, transcriptview.RawOptions{})
	if err != nil {
		t.Fatalf("read raw transcript: %v", err)
	}
	pin := 0
	expanded, err := transcriptview.ReadMarkdownPage(context.Background(), path, "", "local:"+sessionID, schema.SessionMeta{}, transcriptview.MarkdownOptions{
		ExpandTurn: &pin,
		MaxBytes:   transcriptview.MaxExpansionBytes,
	})
	if err != nil {
		t.Fatalf("expand transcript turn: %v", err)
	}
	for surface, content := range map[string]string{
		"jsonl":       raw.Content,
		"expand_turn": expanded.Expansion.Data,
	} {
		if !strings.Contains(content, "9007199254740993") {
			t.Fatalf("%s rounded exact tool-result integer: %s", surface, content)
		}
		if strings.Contains(content, "9007199254740992") {
			t.Fatalf("%s emitted rounded tool-result integer: %s", surface, content)
		}
	}
}

func TestDelegateAttention_RestartReplaysCallerDeliveryCommitWithoutDuplicateToolResult(t *testing.T) {
	stateDir := t.TempDir()
	const (
		rootSessionID   = "root-session"
		ownerDelegateID = "dlg_parent"
		ownerSessionID  = "child-dlg_parent"
	)
	storePath := filepath.Join(jobsDir(stateDir, rootSessionID), "delegates.jsonl")
	store, err := delegatestore.Open(storePath)
	if err != nil {
		t.Fatalf("open delegate store: %v", err)
	}
	c, err := openDelegateTreeController(delegateTreeControllerConfig{
		store:         store,
		rootSessionID: rootSessionID,
		stateDir:      stateDir,
		turnLimit:     2,
		driveLimit:    1,
		now:           func() time.Time { return time.Unix(100, 0).UTC() },
	})
	if err != nil {
		t.Fatalf("open controller: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ownerCreated := delegateControllerCreatedEvent(ownerDelegateID, "")
	ownerCreated.Created.Descriptor.ResolvedProfileID = "openai"
	ownerCreated.Created.Descriptor.ResolvedModel = "gpt-5.2"
	c.mu.Lock()
	_, err = c.appendLocked(ownerCreated)
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("seed owner delegate: %v", err)
	}
	seedDelegateControllerIdle(t, c, "dlg_target", ownerDelegateID)
	seedDelegateControllerDelivery(t, c, "dlg_target")
	seedDelegateControllerDelivery(t, c, "dlg_target")
	plans := c.ReplayDeliveries()
	if len(plans) != 1 {
		t.Fatalf("initial nested delivery plans = %#v, want serialized head", plans)
	}
	firstPlan := plans[0]
	token, admitted, err := c.BeginDelivery(firstPlan)
	if err != nil || !admitted {
		t.Fatalf("BeginDelivery = admitted:%t err:%v", admitted, err)
	}
	commit := &delegateToolResultCommit{controller: c, token: token, deliveryID: firstPlan.deliveryID}

	fs := newAttentionSyncBarrierFS()
	path := transcriptPath(stateDir, ownerSessionID)
	writer, err := transcript.NewWriterWithFS(fs, path, transcript.Header{SessionID: ownerSessionID})
	if err != nil {
		t.Fatalf("NewWriterWithFS: %v", err)
	}
	original := &Session{id: ownerSessionID, stateDir: stateDir, delegateController: c}
	original.attachTranscript(writer, nil)
	c.rootRuntime = original
	original.queueDelegateDeliveryCommit("delegate-send-N", commit)
	fs.arm()
	appendDone := make(chan error, 1)
	go func() { appendDone <- appendDelegateToolResultFixture(original, "delegate-send-N") }()
	select {
	case <-fs.syncEntered:
	case err := <-appendDone:
		t.Fatalf("caller tool result returned before fsync barrier: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close crashed controller store: %v", err)
	}
	fs.release()
	if err := <-appendDone; err == nil {
		t.Fatal("crashed process unexpectedly acknowledged through its closed delegate store")
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close crashed transcript writer: %v", err)
	}
	crashedFold, err := attentionfold.Read(path, ownerSessionID)
	if err != nil {
		t.Fatalf("read crashed caller transcript: %v", err)
	}
	if got := crashedFold.DeliveryCommits[firstPlan.deliveryID]; got != "delegate-send-N" {
		t.Fatalf("crashed caller commit = %q, want exact tool call", got)
	}
	if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{
		ID:              ownerSessionID,
		ParentSessionID: rootSessionID,
		ProfileID:       "openai",
		Model:           "gpt-5.2",
		IsSubagent:      true,
	}); err != nil {
		t.Fatalf("save owner metadata: %v", err)
	}

	adapter := &delegateAttentionPanicProvider{}
	client := llm.NewClient()
	client.Register(adapter)
	fresh := &Session{
		id:       rootSessionID,
		stateDir: stateDir,
		client:   client,
		cfg: SessionConfig{
			StateDir:                   stateDir,
			MaxConcurrentDelegateTurns: 2,
			testOnly: testConfig{sessionInitFault: func(point string) error {
				panic("cold delivery replay constructed a Session at " + point)
			}},
		},
	}
	if err := fresh.bootstrapDelegateResources(); err != nil {
		t.Fatalf("bootstrap fresh controller: %v", err)
	}
	t.Cleanup(func() { _ = fresh.closeOwnedDelegateStore() })
	fresh.delegateController.mu.Lock()
	pending := append([]delegatestore.PendingDelivery(nil), fresh.delegateController.durable["dlg_target"].PendingDeliveries...)
	claims := len(fresh.delegateController.deliveryClaims)
	fresh.delegateController.mu.Unlock()
	fresh.delegateDeliveryMu.Lock()
	queued := append([]delegateDeliveryPlan(nil), fresh.pendingDelegateDeliveries...)
	fresh.delegateDeliveryMu.Unlock()
	if len(pending) != 1 || pending[0].DeliveryID != delegatetree.DeliveryID("dlg_target", 2) || claims != 1 || len(queued) != 1 || queued[0].deliveryID != pending[0].DeliveryID {
		t.Fatalf("cold replay pending=%#v claims=%d queued=%#v, want only claimed N+1 queued for attachment", pending, claims, queued)
	}

	rootPath := transcriptPath(stateDir, rootSessionID)
	reopened, err := transcript.NewWriter(rootPath, transcript.Header{SessionID: rootSessionID})
	if err != nil {
		t.Fatalf("create root transcript: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	fresh.attachTranscript(reopened, nil)
	if err := fresh.flushPendingDelegateDeliveries(); err != nil {
		t.Fatalf("release N+1 after transcript attachment: %v", err)
	}

	fold, err := attentionfold.Read(path, ownerSessionID)
	if err != nil {
		t.Fatalf("read final caller fold: %v", err)
	}
	entries := readAttentionTranscriptEntries(t, path)
	toolResults, firstAttention, secondAttention := 0, 0, 0
	for _, entry := range entries {
		turn := entry.Turn
		if turn.Kind == schema.TurnToolResults {
			toolResults++
		}
		if turn.AttentionID == delegateAttentionID(firstPlan.deliveryID) {
			firstAttention++
		}
		if turn.AttentionID == delegateAttentionID(delegatetree.DeliveryID("dlg_target", 2)) {
			secondAttention++
		}
	}
	if toolResults != 1 || firstAttention != 0 || secondAttention != 1 {
		t.Fatalf("replayed transcript counts tool_results=%d N_attention=%d N+1_attention=%d", toolResults, firstAttention, secondAttention)
	}
	if len(fold.PendingIDs()) != 1 || fold.PendingIDs()[0] != delegateAttentionID(delegatetree.DeliveryID("dlg_target", 2)) {
		t.Fatalf("final pending attention = %#v, want N+1 only", fold.PendingIDs())
	}
	fresh.delegateController.mu.Lock()
	remaining := len(fresh.delegateController.durable["dlg_target"].PendingDeliveries)
	fresh.delegateController.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("pending deliveries after N+1 replay = %d, want 0", remaining)
	}
}

func TestDelegateAttention_BootstrapDrainsRestoredStopAttention(t *testing.T) {
	stateDir := t.TempDir()
	const (
		rootSessionID  = "root-session"
		delegateID     = "dlg_target"
		childSessionID = "child-dlg_target"
		attentionID    = "attention-before-restart-stop"
	)
	storePath := filepath.Join(jobsDir(stateDir, rootSessionID), "delegates.jsonl")
	store, err := delegatestore.Open(storePath)
	if err != nil {
		t.Fatalf("open delegate store: %v", err)
	}
	c, err := openDelegateTreeController(delegateTreeControllerConfig{
		store:         store,
		rootSessionID: rootSessionID,
		stateDir:      stateDir,
		turnLimit:     1,
		driveLimit:    1,
		now:           func() time.Time { return time.Unix(100, 0).UTC() },
	})
	if err != nil {
		_ = store.Close()
		t.Fatalf("open controller: %v", err)
	}
	seedDelegateControllerRunning(t, c, delegateID, "")
	writeDelegateAttentionTranscript(t, stateDir, childSessionID, attentionID)
	if _, _, _, err := c.StopSubtree(rootDelegateActor(rootSessionID), delegateID); err != nil {
		_ = store.Close()
		t.Fatalf("persist stop request: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close crashed delegate store: %v", err)
	}

	fresh := &Session{
		id:       rootSessionID,
		stateDir: stateDir,
		cfg: SessionConfig{
			StateDir:                   stateDir,
			MaxConcurrentDelegateTurns: 1,
		},
	}
	if err := fresh.bootstrapDelegateResources(); err != nil {
		t.Fatalf("bootstrap restored stop: %v", err)
	}
	t.Cleanup(func() { _ = fresh.closeOwnedDelegateStore() })

	fresh.delegateController.mu.Lock()
	aggregate := fresh.delegateController.durable[delegateID]
	stop := fresh.delegateController.stop
	claims := len(fresh.delegateController.deliveryClaims)
	fresh.delegateController.mu.Unlock()
	if stop != nil || aggregate == nil || aggregate.PendingStopSeq != 0 || aggregate.CurrentRunOpen || aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeStopped {
		t.Fatalf("bootstrap restored stop state = stop:%#v aggregate:%#v", stop, aggregate)
	}
	// The stop's discard resolves the row in delegatestore. A child transcript
	// marker is no longer written, so the journal resolution is the record.
	fresh.delegateController.mu.Lock()
	_, resolved := fresh.delegateController.durable[delegateID].ResolvedAttention[attentionID]
	pendingRows := append([]delegatestore.PendingAttention(nil), fresh.delegateController.durable[delegateID].PendingAttention...)
	fresh.delegateController.mu.Unlock()
	if !resolved || len(pendingRows) != 0 {
		t.Fatalf("restored stop attention resolved=%t pending=%#v, want the journal resolution only", resolved, pendingRows)
	}
	fresh.delegateDeliveryMu.Lock()
	queued := append([]delegateDeliveryPlan(nil), fresh.pendingDelegateDeliveries...)
	fresh.delegateDeliveryMu.Unlock()
	if claims != 1 || len(queued) != 1 || queued[0].deliveryID != delegatetree.DeliveryID(delegateID, 1) {
		t.Fatalf("restored stop delivery claims=%d queued=%#v, want one preserved terminal delivery", claims, queued)
	}
}

func TestDelegateAttention_RestoreReconcilesColdCommitBeforeProviderMetadata(t *testing.T) {
	stateDir := t.TempDir()
	rootSessionID := identifier.MustNewSessionID()
	storePath := filepath.Join(jobsDir(stateDir, rootSessionID), "delegates.jsonl")
	store, err := delegatestore.Open(storePath)
	if err != nil {
		t.Fatalf("open delegate store: %v", err)
	}
	c, err := openDelegateTreeController(delegateTreeControllerConfig{
		store:         store,
		rootSessionID: rootSessionID,
		stateDir:      stateDir,
		turnLimit:     2,
		driveLimit:    1,
		now:           func() time.Time { return time.Unix(100, 0).UTC() },
	})
	if err != nil {
		_ = store.Close()
		t.Fatalf("open controller: %v", err)
	}
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	seedDelegateControllerDelivery(t, c, "dlg_target")
	if err := store.Close(); err != nil {
		t.Fatalf("close seeded delegate store: %v", err)
	}

	const callID = "cold-replay-before-provider"
	result := schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed(callID, "delegate_send", "done", false))
	result.DelegateDeliveryCommits = []schema.DelegateDeliveryCommit{{
		ToolCallID: callID,
		DeliveryID: delegatetree.DeliveryID("dlg_target", 1),
	}}
	transcripttest.SeedTranscript(t, stateDir, schema.SessionMeta{ID: rootSessionID}, result)

	var probeErr error
	adapter := &delegateAttentionLiveModelsAdapter{
		onList: func() {
			events, err := delegatestore.ReadEvents(storePath)
			if err != nil {
				probeErr = err
				return
			}
			state, err := delegatestore.Fold(events)
			if err != nil {
				probeErr = err
				return
			}
			if aggregate := state["dlg_target"]; aggregate == nil || len(aggregate.PendingDeliveries) != 0 {
				probeErr = fmt.Errorf("provider metadata observed unreconciled delivery: %#v", aggregate)
			}
		},
	}
	client := llm.NewClient()
	client.Register(adapter)
	restored, err := RestoreSessionFromMetaWithConfig(
		client,
		NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		schema.SessionMeta{ID: rootSessionID, ProfileID: "openai", Model: "gpt-5.2", CreatedAt: time.Unix(100, 0).UTC()},
		RestoreSessionConfig{
			StateDir: stateDir,
			testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
		},
	)
	if err != nil {
		t.Fatalf("restore session: %v", err)
	}
	t.Cleanup(restored.Close)
	if adapter.listCalls != 1 {
		t.Fatalf("provider metadata calls = %d, want 1 after cold replay", adapter.listCalls)
	}
	if probeErr != nil {
		t.Fatal(probeErr)
	}
}

func TestDelegateAttention_RestartReplayRequiresDeliveryIDFromExactPair(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	seedDelegateControllerDelivery(t, c, "dlg_target")
	plans := c.ReplayDeliveries()
	if len(plans) != 1 {
		t.Fatalf("ReplayDeliveries = %#v", plans)
	}

	turn := schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("delegate-call", "delegate_send", "done", false))
	turn.DelegateDeliveryCommits = []schema.DelegateDeliveryCommit{{
		ToolCallID: "delegate-call",
		DeliveryID: "dlg_other/delivery/1",
	}}
	transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "root-session"}, turn)

	pending, err := prepareColdDelegateDeliveryReplay(c, plans)
	if err != nil {
		t.Fatalf("prepare cold replay: %v", err)
	}
	if len(pending) != 1 || pending[0].deliveryID != plans[0].deliveryID {
		t.Fatalf("cold replay accepted mismatched delivery pair: %#v", pending)
	}
	c.mu.Lock()
	durable := append([]delegatestore.PendingDelivery(nil), c.durable["dlg_target"].PendingDeliveries...)
	c.mu.Unlock()
	if len(durable) != 1 || durable[0].DeliveryID != plans[0].deliveryID {
		t.Fatalf("mismatched pair acknowledged source head: %#v", durable)
	}
}

func TestDelegateAttention_ColdReplayRefoldsNextSameOwnerCommit(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 3, 1)
	seedDelegateControllerIdle(t, c, "dlg_parent", "")
	seedDelegateControllerIdle(t, c, "dlg_child_a", "dlg_parent")
	seedDelegateControllerIdle(t, c, "dlg_child_b", "dlg_parent")
	seedDelegateControllerDelivery(t, c, "dlg_child_a")
	seedDelegateControllerDelivery(t, c, "dlg_child_b")

	path := transcriptPath(c.stateDir, "child-dlg_parent")
	message := llm.ToolResultNamed("call-a", "delegate_send", "first", false)
	second := llm.ToolResultNamed("call-b", "delegate_send", "second", false)
	message.Content = append(message.Content, second.Content...)
	results := schema.NewTurn(schema.TurnToolResults, message)
	results.DelegateDeliveryCommits = []schema.DelegateDeliveryCommit{
		{ToolCallID: "call-a", DeliveryID: delegatetree.DeliveryID("dlg_child_a", 1)},
		{ToolCallID: "call-b", DeliveryID: delegatetree.DeliveryID("dlg_child_b", 1)},
	}
	transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "child-dlg_parent"}, results)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read nested caller transcript: %v", err)
	}

	plans := c.ReplayDeliveries()
	if len(plans) != 1 || plans[0].ownerDelegateID != "dlg_parent" {
		t.Fatalf("serialized cold replay plans = %#v", plans)
	}
	pending, err := prepareColdDelegateDeliveryReplay(c, plans)
	if err != nil {
		t.Fatalf("prepare cold replay: %v", err)
	}
	if len(pending) != 0 {
		t.Fatalf("already-committed successor remained pending: %#v", pending)
	}
	c.mu.Lock()
	remainingA := len(c.durable["dlg_child_a"].PendingDeliveries)
	remainingB := len(c.durable["dlg_child_b"].PendingDeliveries)
	c.mu.Unlock()
	if remainingA != 0 || remainingB != 0 {
		t.Fatalf("cold committed deliveries remain: child_a=%d child_b=%d", remainingA, remainingB)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reread nested caller transcript: %v", err)
	}
	if !bytes.Equal(after, before) {
		t.Fatal("cold commit replay mutated the nested caller transcript")
	}
}

func TestDelegateAttention_ColdReplayRefoldsMixedSameOwnerCommits(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 3, 1)
	seedDelegateControllerIdle(t, c, "dlg_parent", "")
	seedDelegateControllerIdle(t, c, "dlg_child_a", "dlg_parent")
	seedDelegateControllerIdle(t, c, "dlg_child_b", "dlg_parent")
	seedDelegateControllerDelivery(t, c, "dlg_child_a")
	seedDelegateControllerDelivery(t, c, "dlg_child_b")

	path := transcriptPath(c.stateDir, "child-dlg_parent")
	results := schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("call-b", "delegate_send", "second", false))
	results.DelegateDeliveryCommits = []schema.DelegateDeliveryCommit{{
		ToolCallID: "call-b",
		DeliveryID: delegatetree.DeliveryID("dlg_child_b", 1),
	}}
	transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "child-dlg_parent"}, results)

	plans := c.ReplayDeliveries()
	if len(plans) != 1 || plans[0].delegateID != "dlg_child_a" {
		t.Fatalf("initial serialized cold replay plans = %#v", plans)
	}
	pending, err := prepareColdDelegateDeliveryReplay(c, plans)
	if err != nil {
		t.Fatalf("prepare mixed cold replay: %v", err)
	}
	if len(pending) != 1 || pending[0].delegateID != "dlg_child_a" {
		t.Fatalf("mixed cold replay pending = %#v, want only uncommitted child A", pending)
	}
	pump := &Session{delegateController: c}
	c.rootRuntime = pump
	pump.pendingDelegateDeliveries = append(pump.pendingDelegateDeliveries, pending...)
	if err := pump.flushPendingDelegateDeliveries(); err != nil {
		t.Fatalf("flush mixed cold replay: %v", err)
	}

	fold, err := attentionfold.Read(path, "child-dlg_parent")
	if err != nil {
		t.Fatalf("read mixed cold replay fold: %v", err)
	}
	aID := delegateAttentionID(delegatetree.DeliveryID("dlg_child_a", 1))
	bID := delegateAttentionID(delegatetree.DeliveryID("dlg_child_b", 1))
	if _, exists := fold.Content[bID]; exists {
		t.Fatalf("already-committed child B gained duplicate attention %q", bID)
	}
	if pendingIDs := fold.PendingIDs(); !reflect.DeepEqual(pendingIDs, []string{aID}) {
		t.Fatalf("mixed cold replay pending attention = %#v, want only child A", pendingIDs)
	}
	c.mu.Lock()
	remainingA := len(c.durable["dlg_child_a"].PendingDeliveries)
	remainingB := len(c.durable["dlg_child_b"].PendingDeliveries)
	c.mu.Unlock()
	if remainingA != 0 || remainingB != 0 {
		t.Fatalf("mixed cold replay retained source deliveries: child_a=%d child_b=%d", remainingA, remainingB)
	}
}

func TestDelegateAttention_LiveReplayHonorsDurableCallerCommit(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	seedDelegateControllerDelivery(t, c, "dlg_target")

	const sessionID = "root-session"
	path := transcriptPath(c.stateDir, sessionID)
	writer, err := transcript.NewWriter(path, transcript.Header{SessionID: sessionID})
	if err != nil {
		t.Fatalf("create caller transcript: %v", err)
	}
	root := &Session{id: sessionID, stateDir: c.stateDir, delegateController: c}
	root.attachTranscript(writer, nil)
	t.Cleanup(func() { _ = root.closeAttachedTranscript() })
	c.rootRuntime = root

	deliveryID := delegatetree.DeliveryID("dlg_target", 1)
	results := schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("delegate-call", "delegate_send", "done", false))
	results.DelegateDeliveryCommits = []schema.DelegateDeliveryCommit{{
		ToolCallID: "delegate-call",
		DeliveryID: deliveryID,
	}}
	if err := root.writeTranscriptDurable(results); err != nil {
		t.Fatalf("append durable caller commit: %v", err)
	}

	plans := c.ReplayDeliveries()
	if len(plans) != 1 {
		t.Fatalf("live replay plans = %#v, want one", plans)
	}
	if err := root.executeDelegateMutationPlans(delegateMutationPlans{deliveries: plans}); err != nil {
		t.Fatalf("execute live replay: %v", err)
	}

	fold, err := attentionfold.Read(path, sessionID)
	if err != nil {
		t.Fatalf("read live caller fold: %v", err)
	}
	if _, exists := fold.Content[delegateAttentionID(deliveryID)]; exists {
		t.Fatalf("durably committed live delivery %q gained duplicate attention", deliveryID)
	}
	c.mu.Lock()
	remaining := len(c.durable["dlg_target"].PendingDeliveries)
	c.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("durably committed live delivery remained pending: %d", remaining)
	}
	root.attentionMu.Lock()
	wakeIDs := len(root.rootAttentionWakeIDs)
	wakeArmed := root.rootAttentionWake
	root.attentionMu.Unlock()
	if wakeIDs != 0 || wakeArmed {
		t.Fatalf("durably committed live delivery armed phantom root attention: ids=%d armed=%t", wakeIDs, wakeArmed)
	}
}

func TestDelegateAttention_PostAckArmReadFailureRetriesExactID(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	clock := agenttest.NewFakeClock()
	root := newSession(t,
		withDir(stateDir),
		withConfig(SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1, clock: clock}),
		withSteps(func(llm.Request) llm.Response {
			return agenttest.CommunicateResponse(true, "retried exact attention")
		}),
	)
	c := root.delegateController
	c.mu.Lock()
	created := delegateControllerCreatedEvent("dlg_target", "")
	created.Created.Descriptor.OwnerSessionID = root.ID()
	_, err := c.appendLocked(created)
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("seed target delegate: %v", err)
	}
	seedDelegateControllerDelivery(t, c, "dlg_target")
	plans := c.ReplayDeliveries()
	if len(plans) != 1 {
		t.Fatalf("delivery plans = %#v, want one", plans)
	}

	readCalls := 0
	injected := errors.New("injected post-ack attention fold failure")
	root.cfg.testOnly.delegateAttentionReadFold = func(path, sessionID string) (attentionfold.Fold, error) {
		readCalls++
		if readCalls == 3 {
			return attentionfold.Fold{}, injected
		}
		return attentionfold.Read(path, sessionID)
	}
	wakes := make(chan struct{}, 2)
	root.SetNotifyFunc(func() { wakes <- struct{}{} })
	retryTimersBefore := clock.BlockedCount()
	err = root.executeDelegateMutationPlans(delegateMutationPlans{deliveries: plans})
	if !errors.Is(err, injected) {
		t.Fatalf("delivery error = %v, want post-ack fold failure", err)
	}
	c.mu.Lock()
	remaining := len(c.durable["dlg_target"].PendingDeliveries)
	receipts := len(c.deliveries)
	c.mu.Unlock()
	if remaining != 0 || receipts != 0 {
		t.Fatalf("source after injected arm failure = pending:%d receipts:%d, want acknowledged and released", remaining, receipts)
	}
	select {
	case <-wakes:
		t.Fatal("post-ack fold failure emitted an unverified wake")
	default:
	}
	if got := clock.BlockedCount(); got != retryTimersBefore+1 {
		t.Fatalf("post-ack fold failure retry timers = %d, want baseline %d plus one", got, retryTimersBefore)
	}
	root.cfg.testOnly.delegateAttentionReadFold = nil
	clock.Advance(backoff.InitialDelay)
	<-wakes
	if _, err := root.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("consume retried exact attention: %v", err)
	}
	attentionID := delegateAttentionID(delegatetree.DeliveryID("dlg_target", 1))
	fold, err := attentionfold.Read(transcriptPath(stateDir, root.ID()), root.ID())
	if err != nil {
		t.Fatalf("read retried attention fold: %v", err)
	}
	if got := fold.Resolutions[attentionID]; got != attentionfold.Consumed {
		t.Fatalf("retried attention resolution = %q, want consumed", got)
	}
}

func TestDelegateAttention_ColdPostAckReadFailureRetriesExactID(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	const attentionID = "watch:cold-post-ack:1"
	path := transcriptPath(c.stateDir, "child-dlg_target")
	writeDelegateAttentionTranscript(t, c.stateDir, "child-dlg_target", attentionID)

	clock := agenttest.NewFakeClock()
	root := &Session{
		id:                     "root-session",
		stateDir:               c.stateDir,
		state:                  SessionIdle,
		clock:                  clock,
		delegateController:     c,
		delegateRootSessionID:  "root-session",
		ownsDelegateController: true,
	}
	c.rootRuntime = root
	wakes := make(chan struct{}, 1)
	root.SetNotifyFunc(func() { wakes <- struct{}{} })
	retryTimersBefore := clock.BlockedCount()

	backup := path + ".readable"
	if err := os.Rename(path, backup); err != nil {
		t.Fatalf("hide cold attention transcript: %v", err)
	}
	if err := os.Mkdir(path, 0o755); err != nil {
		_ = os.Rename(backup, path)
		t.Fatalf("install cold attention read fault: %v", err)
	}
	err := c.armColdDelegateAttention("dlg_target", attentionID)
	if err == nil {
		t.Fatal("cold post-ack attention fold unexpectedly succeeded")
	}
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove cold attention read fault: %v", err)
	}
	if err := os.Rename(backup, path); err != nil {
		t.Fatalf("restore cold attention transcript: %v", err)
	}
	if got := clock.BlockedCount(); got != retryTimersBefore {
		t.Fatalf("cold fold failure created a second arm mirror timer: got %d, want baseline %d", got, retryTimersBefore)
	}
	if root.sessionWorkPending() || len(attentionWakeIDsOf(c, "dlg_target")) != 0 {
		t.Fatalf("failed cold fold published unverified attention: work=%t unresolved=%#v", root.sessionWorkPending(), attentionWakeIDsOf(c, "dlg_target"))
	}
	if err := c.armColdDelegateAttention("dlg_target", attentionID); err != nil {
		t.Fatalf("caller retry cold attention: %v", err)
	}
	<-wakes
	delegateID, gotAttentionID, pending := c.nextIdleDelegateAttention()
	if !pending || delegateID != "dlg_target" || gotAttentionID != attentionID {
		t.Fatalf("retried cold attention = delegate:%q attention:%q pending:%t", delegateID, gotAttentionID, pending)
	}
}

func TestDelegateAttention_SettledResidentChildStartsExactAttentionGeneration(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	attentionEntered := make(chan struct{})
	releaseAttention := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(releaseAttention) }) })
	attentionContent := `<job-notification event="watch_send">drive exact attention</job-notification>`
	attentionSeen := false
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "initial run complete") },
		func(request llm.Request) llm.Response {
			attentionSeen = requestContainsText(request, attentionContent)
			close(attentionEntered)
			<-releaseAttention
			return agenttest.CommunicateResponse(true, "attention handled")
		},
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	// The generation this test asserts is published by the attention wake's
	// start commit, on the owner's drive path. armDelegateAttention below does
	// not promise to have done that by the time it returns: it either opens
	// the wake itself or leaves it armed for that drive path, and both are
	// correct. Reading the aggregate straight after the arm therefore asserts
	// one of the two schedules rather than the rule, which is how this fixture
	// failed on a loaded runner (#1294). This observer is the edge the read
	// actually depends on -- it fires with the generation committed and the
	// run goroutine not yet started.
	attentionCommitted := make(chan struct{})
	var committedOnce sync.Once
	updateSessionTestConfig(root, func(cfg *testConfig) {
		cfg.delegateAttentionStartCommitted = func(*subagent) {
			committedOnce.Do(func() { close(attentionCommitted) })
		}
	})
	outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "warm retained runtime", 60_000)
	if outcome.result.Err != nil || outcome.commit == nil {
		t.Fatalf("initial stable run = %#v", outcome)
	}
	plans, err := outcome.commit.Complete(true)
	if err != nil {
		t.Fatalf("acknowledge initial stable result: %v", err)
	}
	if err := root.executeDelegateMutationPlans(plans); err != nil {
		t.Fatalf("execute initial delivery acknowledgement: %v", err)
	}
	sub := root.subagents.get(fixture.childID)
	if sub == nil || sub.sess == nil {
		t.Fatal("initial stable run retained no resident child")
	}
	const attentionID = "watch:resident-attention:1"
	if appended, err := sub.sess.appendDelegateNotificationDurably(attentionID, attentionContent); err != nil || !appended {
		t.Fatalf("append resident attention = appended:%t err:%v", appended, err)
	}
	if err := sub.sess.armDelegateAttention(attentionID); err != nil {
		t.Fatalf("arm resident attention: %v", err)
	}
	<-attentionCommitted
	root.delegateController.mu.Lock()
	aggregate := root.delegateController.durable[fixture.delegateID]
	generation := aggregate.Generation
	trigger := aggregate.Trigger
	open := aggregate.CurrentRunOpen
	root.delegateController.mu.Unlock()
	if generation != 2 || trigger != delegatestore.TriggerAttention || !open {
		t.Fatalf("attention wake durable generation = generation:%d trigger:%q open:%t, want 2/attention/open", generation, trigger, open)
	}
	<-attentionEntered
	if !attentionSeen {
		t.Fatal("attention generation provider request omitted the exact durable attention")
	}
	releaseOnce.Do(func() { close(releaseAttention) })
	waitForStableSupervisionRun(t, root, fixture.childID)
	// The store queue is the authority for a settled child turn: the
	// presented row leaves it, with no transcript resolution marker.
	pending, err := sub.sess.pendingDelegateAttentionIDs()
	if err != nil {
		t.Fatalf("read settled child attention: %v", err)
	}
	if slices.Contains(pending, attentionID) {
		t.Fatalf("settled child attention %q is still queued, want consumed", attentionID)
	}
}

func TestDelegateAttention_RestoreSessionStartCountsColdReplayAppend(t *testing.T) {
	stateDir := t.TempDir()
	const sessionID = "01ATTENTIONREPLAYCOUNT01"
	store, err := delegatestore.Open(filepath.Join(jobsDir(stateDir, sessionID), "delegates.jsonl"))
	if err != nil {
		t.Fatalf("open delegate store: %v", err)
	}
	c, err := openDelegateTreeController(delegateTreeControllerConfig{
		store:         store,
		rootSessionID: sessionID,
		stateDir:      stateDir,
		turnLimit:     2,
		driveLimit:    1,
		now:           func() time.Time { return time.Unix(100, 0).UTC() },
	})
	if err != nil {
		t.Fatalf("open controller: %v", err)
	}
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	seedDelegateControllerDelivery(t, c, "dlg_target")
	seedDelegateControllerDelivery(t, c, "dlg_target")
	firstDeliveryID := delegatetree.DeliveryID("dlg_target", 1)
	if err := store.Close(); err != nil {
		t.Fatalf("close delegate store: %v", err)
	}

	path := transcriptPath(stateDir, sessionID)
	results := schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("delegate-call", "delegate_send", "done", false))
	results.DelegateDeliveryCommits = []schema.DelegateDeliveryCommit{{ToolCallID: "delegate-call", DeliveryID: firstDeliveryID}}
	transcripttest.SeedTranscript(t, stateDir, schema.SessionMeta{
		ID:        sessionID,
		ProfileID: "openai",
		Model:     "gpt-5.2",
	}, results)

	meta := schema.SessionMeta{
		ID:        sessionID,
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Config: (SessionConfig{
			MaxConcurrentDelegateTurns: 2,
		}).toSnapshot(),
	}
	restored, err := RestoreSessionFromMeta(newAskRestoreClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(stateDir), meta, stateDir)
	if err != nil {
		t.Fatalf("RestoreSessionFromMeta: %v", err)
	}
	defer restored.Close()
	start, ok := resumeTurnSeedFindSessionStart(t, restored)
	if !ok {
		t.Fatal("restored session emitted no SESSION_START")
	}
	_, entries, _, err := transcriptview.ReadTranscript(context.Background(), path, "")
	if err != nil {
		t.Fatalf("read restored transcript: %v", err)
	}
	if len(entries) != 2 || entries[1].Turn.AttentionID != delegateAttentionID(delegatetree.DeliveryID("dlg_target", 2)) {
		t.Fatalf("restored transcript entries = %#v, want committed N plus N+1 attention", entries)
	}
	if start.TranscriptEntries != len(entries) {
		t.Fatalf("SESSION_START transcript entries = %d, durable entries after replay = %d", start.TranscriptEntries, len(entries))
	}
}

func TestDelegateAttention_StopDrainDoesNotResolveAttentionTwice(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	const (
		sessionID   = "child-dlg_target"
		attentionID = "attention-before-stop"
	)
	writeDelegateAttentionTranscript(t, c.stateDir, sessionID, attentionID)

	result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	root := &Session{delegateController: c}
	if err := c.drainStop(context.Background(), c.stopForResult(result), root); err != nil {
		t.Fatalf("drain stop with root mutation executor: %v", err)
	}
	// The drain resolves the row in delegatestore once: the queue is empty and
	// the journal holds exactly one resolution for the id. The transcript keeps
	// the rendered message because a child resolution writes no marker.
	events, err := c.store.Load()
	if err != nil {
		t.Fatalf("load delegate journal: %v", err)
	}
	resolutions := 0
	for _, event := range events {
		if event.DelegateID == "dlg_target" && event.AttentionResolved != nil && event.AttentionResolved.AttentionID == attentionID {
			resolutions++
		}
	}
	c.mu.Lock()
	aggregate := c.durable["dlg_target"]
	pendingRows := len(aggregate.PendingAttention)
	_, resolved := aggregate.ResolvedAttention[attentionID]
	c.mu.Unlock()
	if resolutions != 1 || pendingRows != 0 || !resolved {
		t.Fatalf("stop drain resolutions=%d pending=%d resolved=%t, want one journal resolution", resolutions, pendingRows, resolved)
	}
}

func TestDelegateAttention_BootstrapFlushRoutesNestedDeliveryToOwner(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 2, 1)
	seedDelegateControllerIdle(t, c, "dlg_parent", "")
	seedDelegateControllerIdle(t, c, "dlg_child", "dlg_parent")
	seedDelegateControllerDelivery(t, c, "dlg_child")

	const (
		rootSessionID  = "root-session"
		ownerSessionID = "child-dlg_parent"
	)
	ownerPath := transcriptPath(c.stateDir, ownerSessionID)
	transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: ownerSessionID})
	rootPath := transcriptPath(c.stateDir, rootSessionID)
	rootWriter, err := transcript.NewWriter(rootPath, transcript.Header{SessionID: rootSessionID})
	if err != nil {
		t.Fatalf("create root transcript: %v", err)
	}
	t.Cleanup(func() { _ = rootWriter.Close() })
	root := &Session{id: rootSessionID, stateDir: c.stateDir, delegateController: c}
	root.attachTranscript(rootWriter, nil)
	c.rootRuntime = root

	plans := c.ReplayDeliveries()
	if len(plans) != 1 || plans[0].ownerDelegateID != "dlg_parent" {
		t.Fatalf("nested delivery plans = %#v", plans)
	}
	root.pendingDelegateDeliveries = append(root.pendingDelegateDeliveries, plans[0])
	if err := root.flushPendingDelegateDeliveries(); err != nil {
		t.Fatalf("flush pending nested delivery: %v", err)
	}

	attentionID := delegateAttentionID(plans[0].deliveryID)
	ownerFold, err := attentionfold.Read(ownerPath, ownerSessionID)
	if err != nil {
		t.Fatalf("read owner attention: %v", err)
	}
	if pending := ownerFold.PendingIDs(); !reflect.DeepEqual(pending, []string{attentionID}) {
		t.Fatalf("owner pending attention = %#v, want %q", pending, attentionID)
	}
	rootFold, err := attentionfold.Read(rootPath, rootSessionID)
	if err != nil {
		t.Fatalf("read root attention: %v", err)
	}
	if pending := rootFold.PendingIDs(); len(pending) != 0 {
		t.Fatalf("nested delivery leaked to root attention: %#v", pending)
	}
}

func TestDelegateAttention_ColdDeliveryClaimFencesOwnerRestore(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 2, 1)
	seedDelegateControllerIdle(t, c, "dlg_parent", "")
	seedDelegateControllerIdle(t, c, "dlg_child", "dlg_parent")
	seedDelegateControllerDelivery(t, c, "dlg_child")

	plans := c.ReplayDeliveries()
	if len(plans) != 1 || plans[0].ownerDelegateID != "dlg_parent" {
		t.Fatalf("cold owner delivery plans = %#v", plans)
	}
	reservation, err := c.ReserveStart(rootDelegateActor("root-session"), "dlg_parent")
	if err != nil {
		t.Fatalf("ReserveStart owner: %v", err)
	}
	if _, err := c.CommitStart(reservation); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("CommitStart with cold delivery claim = %v, want target busy", err)
	}
	c.mu.Lock()
	aggregate := c.durable["dlg_parent"]
	phase, generation := aggregate.Phase, aggregate.Generation
	c.mu.Unlock()
	if phase != delegatestore.PhaseIdle || generation != 0 {
		t.Fatalf("owner mutated across cold delivery claim: phase=%s generation=%d", phase, generation)
	}
}

func TestDelegateAttention_RestoringOwnerDefersColdDeliveryUntilRuntimeAttach(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 2, 1)
	seedDelegateControllerIdle(t, c, "dlg_parent", "")
	seedDelegateControllerIdle(t, c, "dlg_child", "dlg_parent")
	seedDelegateControllerDelivery(t, c, "dlg_child")

	reservation, err := c.ReserveStart(rootDelegateActor("root-session"), "dlg_parent")
	if err != nil {
		t.Fatalf("ReserveStart owner: %v", err)
	}
	started, err := c.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart owner: %v", err)
	}
	if plans := c.ReplayDeliveries(); len(plans) != 0 {
		t.Fatalf("delivery entered cold owner transcript during restore: %#v", plans)
	}

	ownerPath := transcriptPath(c.stateDir, "child-dlg_parent")
	ownerWriter, err := transcript.NewWriter(ownerPath, transcript.Header{SessionID: "child-dlg_parent"})
	if err != nil {
		t.Fatalf("create owner transcript: %v", err)
	}
	t.Cleanup(func() { _ = ownerWriter.Close() })
	owner := &Session{id: "child-dlg_parent", stateDir: c.stateDir, delegateController: c}
	owner.attachTranscript(ownerWriter, nil)
	if err := c.AttachRuntime(started.lease, owner); err != nil {
		t.Fatalf("AttachRuntime owner: %v", err)
	}
	claim, err := c.BeginStartInput(started.lease)
	if err != nil {
		t.Fatalf("BeginStartInput owner: %v", err)
	}
	plans, err := c.CompleteStartInput(claim, true, delegateFinish{})
	if err != nil {
		t.Fatalf("CompleteStartInput owner: %v", err)
	}
	if len(plans.deliveries) != 1 || plans.deliveries[0].receiver != owner || plans.deliveries[0].ownerDelegateID != "dlg_parent" {
		t.Fatalf("post-attach owner deliveries = %#v", plans.deliveries)
	}
}

func TestDelegateAttention_ColdOwnerSerializesTranscriptDeliveries(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 3, 1)
	seedDelegateControllerIdle(t, c, "dlg_parent", "")
	seedDelegateControllerIdle(t, c, "dlg_child_a", "dlg_parent")
	seedDelegateControllerIdle(t, c, "dlg_child_b", "dlg_parent")
	seedDelegateControllerDelivery(t, c, "dlg_child_a")
	seedDelegateControllerDelivery(t, c, "dlg_child_b")

	ownerPath := transcriptPath(c.stateDir, "child-dlg_parent")
	transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "child-dlg_parent"})

	plans := c.ReplayDeliveries()
	if len(plans) != 1 {
		t.Fatalf("simultaneous cold owner plans = %#v, want one receiver receipt", plans)
	}
	next, err := deliverDelegatePacket(plans[0], plans[0].receiver)
	if err != nil {
		t.Fatalf("deliver first cold packet: %v", err)
	}
	if len(next.deliveries) != 1 || next.deliveries[0].ownerDelegateID != "dlg_parent" {
		t.Fatalf("next cold owner delivery = %#v", next.deliveries)
	}
	if _, err := deliverDelegatePacket(next.deliveries[0], next.deliveries[0].receiver); err != nil {
		t.Fatalf("deliver second cold packet: %v", err)
	}
	fold, err := attentionfold.Read(ownerPath, "child-dlg_parent")
	if err != nil {
		t.Fatalf("read owner transcript: %v", err)
	}
	if got := len(fold.PendingIDs()); got != 2 {
		t.Fatalf("serialized cold owner attention count = %d, want 2", got)
	}
}

func TestDelegateAttention_FailedFlushRetainsDeliveryForLiveRetry(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	seedDelegateControllerDelivery(t, c, "dlg_target")

	path := transcriptPath(c.stateDir, "root-session")
	writer, err := transcript.NewWriter(path, transcript.Header{SessionID: "root-session"})
	if err != nil {
		t.Fatalf("create root transcript: %v", err)
	}
	root := &Session{id: "root-session", stateDir: c.stateDir, delegateController: c}
	root.attachTranscript(writer, nil)
	c.rootRuntime = root
	plans := c.ReplayDeliveries()
	if len(plans) != 1 {
		t.Fatalf("ReplayDeliveries = %#v", plans)
	}
	root.pendingDelegateDeliveries = append(root.pendingDelegateDeliveries, plans[0])
	if err := writer.Close(); err != nil {
		t.Fatalf("close transcript writer: %v", err)
	}
	if err := root.flushPendingDelegateDeliveries(); err == nil {
		t.Fatal("flush with closed transcript writer succeeded")
	}
	root.delegateDeliveryMu.Lock()
	queued := append([]delegateDeliveryPlan(nil), root.pendingDelegateDeliveries...)
	root.delegateDeliveryMu.Unlock()
	if len(queued) != 1 || queued[0].deliveryID != plans[0].deliveryID || queued[0].claim == plans[0].claim {
		t.Fatalf("retry queue = %#v, want fresh claim for %q", queued, plans[0].deliveryID)
	}
	c.mu.Lock()
	pending := append([]delegatestore.PendingDelivery(nil), c.durable["dlg_target"].PendingDeliveries...)
	c.mu.Unlock()
	if len(pending) != 1 || pending[0].DeliveryID != plans[0].deliveryID {
		t.Fatalf("durable delivery after failed flush = %#v", pending)
	}
}

func TestDelegateAttention_FailedMutationQueueRetainsOtherOwners(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 3, 1)
	seedDelegateControllerIdle(t, c, "dlg_a_root", "")
	seedDelegateControllerIdle(t, c, "dlg_parent", "")
	seedDelegateControllerIdle(t, c, "dlg_z_child", "dlg_parent")
	seedDelegateControllerDelivery(t, c, "dlg_a_root")
	seedDelegateControllerDelivery(t, c, "dlg_z_child")

	rootPath := transcriptPath(c.stateDir, "root-session")
	rootWriter, err := transcript.NewWriter(rootPath, transcript.Header{SessionID: "root-session"})
	if err != nil {
		t.Fatalf("create root transcript: %v", err)
	}
	root := &Session{id: "root-session", stateDir: c.stateDir, delegateController: c}
	root.attachTranscript(rootWriter, nil)
	c.rootRuntime = root
	transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "child-dlg_parent"})
	plans := c.ReplayDeliveries()
	if len(plans) != 2 || plans[0].delegateID != "dlg_a_root" || plans[1].delegateID != "dlg_z_child" {
		t.Fatalf("multi-owner replay plans = %#v", plans)
	}
	if err := rootWriter.Close(); err != nil {
		t.Fatalf("close root transcript writer: %v", err)
	}
	if err := root.executeDelegateMutationPlans(delegateMutationPlans{deliveries: plans}); err == nil {
		t.Fatal("multi-owner delivery execution unexpectedly succeeded")
	}
	root.delegateDeliveryMu.Lock()
	queued := append([]delegateDeliveryPlan(nil), root.pendingDelegateDeliveries...)
	root.delegateDeliveryMu.Unlock()
	if len(queued) != 2 || queued[0].delegateID != "dlg_a_root" || queued[1].delegateID != "dlg_z_child" {
		t.Fatalf("multi-owner retry queue = %#v, want failed head plus unprocessed owner", queued)
	}
}

func TestDelegateAttention_FailedTerminalDeliveryRetriesFromRootPump(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")

	fs := newAttentionFailNextSyncFS()
	rootPath := transcriptPath(c.stateDir, "root-session")
	rootWriter, err := transcript.NewWriterWithFS(fs, rootPath, transcript.Header{SessionID: "root-session"})
	if err != nil {
		t.Fatalf("create root transcript: %v", err)
	}
	t.Cleanup(func() { _ = rootWriter.Close() })
	clock := agenttest.NewFakeClock()
	root := &Session{id: "root-session", stateDir: c.stateDir, delegateController: c, stream: newEventStream(16), profile: NewOpenAIProfile("gpt-5.2"), clock: clock}
	root.contextMgr = contextmgr.NewManager(root.profile, nil, newAuxCaller(nil))
	root.sessionCtx, root.cancelFunc = context.WithCancel(context.Background())
	t.Cleanup(root.cancelFunc)
	root.attachTranscript(rootWriter, nil)
	c.rootRuntime = root
	wakes := make(chan struct{}, 4)
	root.SetNotifyFunc(func() { wakes <- struct{}{} })
	child := &Session{id: "child-dlg_target", stateDir: c.stateDir, delegateController: c}

	lease, _ := startDelegateDeliveryGeneration(t, c, "dlg_target", false)
	plans := finishDelegateDeliveryGeneration(t, c, lease, "terminal result")
	if len(plans.deliveries) != 1 {
		t.Fatalf("terminal delivery plans = %#v", plans.deliveries)
	}
	fs.failNextSync()
	if err := child.executeDelegateMutationPlans(plans); err == nil {
		t.Fatal("terminal delivery unexpectedly survived injected owner transcript failure")
	}
	child.delegateDeliveryMu.Lock()
	childQueued := len(child.pendingDelegateDeliveries)
	child.delegateDeliveryMu.Unlock()
	root.delegateDeliveryMu.Lock()
	rootQueued := len(root.pendingDelegateDeliveries)
	root.delegateDeliveryMu.Unlock()
	if childQueued != 0 || rootQueued != 1 {
		t.Fatalf("delivery retry ownership child=%d root=%d, want child=0 root=1", childQueued, rootQueued)
	}
	select {
	case <-wakes:
	default:
		t.Fatal("root retry drive emitted no wake")
	}
	if !root.sessionWorkPending() {
		t.Fatal("root retry drive did not expose autonomous work")
	}

	fs.failNextSync()
	if _, err := root.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("consume first root delivery wake: %v", err)
	}
	c.mu.Lock()
	remainingAfterRetryFailure := len(c.durable["dlg_target"].PendingDeliveries)
	c.mu.Unlock()
	if remainingAfterRetryFailure != 1 {
		t.Fatalf("pending deliveries after second transient failure = %d, want 1", remainingAfterRetryFailure)
	}
	select {
	case <-wakes:
		t.Fatal("second transient failure spun an immediate retry")
	default:
	}
	root.delegateDeliveryMu.Lock()
	retryActive := root.delegateDeliveryRetry.Active()
	retryDelay := root.delegateDeliveryRetry.Delay()
	root.delegateDeliveryMu.Unlock()
	if !retryActive || retryDelay != backoff.InitialDelay {
		t.Fatalf("paced root retry state active=%v delay=%v, want active with initial delay", retryActive, retryDelay)
	}
	clock.Advance(backoff.InitialDelay)
	select {
	case <-wakes:
	case <-time.After(30 * time.Second):
		t.Fatal("second transient failure did not re-arm a paced wake")
	}
	if _, err := root.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("consume paced root delivery wake: %v", err)
	}
	c.mu.Lock()
	remaining := len(c.durable["dlg_target"].PendingDeliveries)
	c.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("pending terminal deliveries after root retry = %d, want 0", remaining)
	}
}

func TestDelegateAttention_DeliveryDeferredDuringProcessingArmsWake(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	seedDelegateControllerDelivery(t, c, "dlg_target")
	path := transcriptPath(c.stateDir, "root-session")
	writer, err := transcript.NewWriter(path, transcript.Header{SessionID: "root-session"})
	if err != nil {
		t.Fatalf("create root transcript: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	root := &Session{id: "root-session", stateDir: c.stateDir, delegateController: c, state: SessionProcessing}
	root.attachTranscript(writer, nil)
	c.rootRuntime = root
	wakes := make(chan struct{}, 1)
	root.SetNotifyFunc(func() { wakes <- struct{}{} })
	plans := c.ReplayDeliveries()
	if len(plans) != 1 {
		t.Fatalf("ReplayDeliveries = %#v", plans)
	}
	_, deferred, err := root.acceptDelegateDeliveryPlan(plans[0])
	if err != nil || !deferred {
		t.Fatalf("accept processing delivery = deferred %v err %v", deferred, err)
	}
	select {
	case <-wakes:
	default:
		t.Fatal("processing deferral emitted no autonomous wake")
	}
	if !root.sessionWorkPending() {
		t.Fatal("processing deferral did not expose autonomous work")
	}
}
