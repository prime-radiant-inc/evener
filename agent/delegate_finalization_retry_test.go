package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/delegatestore"
	tool "primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// unsettledDelegate is a delegate whose run ended with the report "done" while
// its journal refused the batches that settle a generation.
type unsettledDelegate struct {
	s          *Session
	clock      *agenttest.FakeClock
	delegateID string
	child      *Session
	// full keeps the journal refusing; refused counts the refusals.
	full    atomic.Bool
	refused atomic.Int32
}

// newUnsettledDelegate runs a delegate to its end against a journal that
// refuses every batch holding an event of one of kinds.
func newUnsettledDelegate(t *testing.T, kinds ...delegatestore.EventKind) *unsettledDelegate {
	t.Helper()
	u := &unsettledDelegate{clock: agenttest.NewFakeClock()}
	ended := make(chan *subagent, 1)
	s := newRealDelegateRoot(t, u.clock, func(cfg *SessionConfig) {
		cfg.testOnly.subagentAfterFinalStatePublish = func(a *subagent) { ended <- a }
	})
	u.s = s
	u.full.Store(true)
	s.delegateController.mu.Lock()
	s.delegateController.appendFault = func(events []delegatestore.Event) error {
		if u.full.Load() && slices.ContainsFunc(events, func(e delegatestore.Event) bool { return slices.Contains(kinds, e.Kind) }) {
			u.refused.Add(1)
			return syscall.ENOSPC
		}
		return nil
	}
	s.delegateController.mu.Unlock()
	receipt := createRealDelegate(t, s, "Find the race.", "unsettled")
	u.delegateID = receipt.DelegateID
	child := <-ended
	u.child = child.sess
	child.mu.Lock()
	done := child.done
	child.mu.Unlock()
	<-done
	return u
}

// newRealDelegateRoot starts a root session against a real state directory and
// workspace, with its provider answering every request with a final response.
func newRealDelegateRoot(t *testing.T, clock *agenttest.FakeClock, configure func(*SessionConfig)) *Session {
	t.Helper()
	client := llm.NewClient()
	client.Register(&agenttest.ScriptedAdapter{Provider: "openai", Responder: func(llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	}})
	workspace := realTempDirForTest(t)
	cfg := SessionConfig{
		StateDir:         realTempDirForTest(t),
		MaxSubagentDepth: 2,
		ForceRealIO:      true,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			sandboxProber:       bwrapCapableProber(workspace),
		},
	}
	if clock != nil {
		cfg.clock = clock
	}
	if configure != nil {
		configure(&cfg)
	}
	s, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(workspace), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(s.Close)
	return s
}

// createRealDelegate starts the first delegate through the root's tool and
// returns its create receipt.
func createRealDelegate(t *testing.T, s *Session, prompt, name string) delegateCreateResult {
	t.Helper()
	create := executeDelegateTool(context.Background(), s, "call_create", "delegate", map[string]any{"prompt": prompt, "name": name})
	var receipt delegateCreateResult
	if err := json.Unmarshal([]byte(create.Output), &receipt); err != nil || receipt.DelegateID == "" {
		t.Fatalf("delegate receipt %q names no delegate: %v", create.Output, err)
	}
	return receipt
}

// retry lets one longest retry delay pass and waits for what it started.
func (u *unsettledDelegate) retry() {
	u.clock.Advance(backoff.MaxDelay)
	u.clock.Drain()
}

// finishes returns the run-finished events the journal holds.
func (u *unsettledDelegate) finishes(t *testing.T) []delegatestore.RunFinished {
	t.Helper()
	events, err := delegatestore.ReadEvents(delegateResourceStorePath(u.s.stateDir, u.s.id))
	if err != nil {
		t.Fatalf("read delegate journal: %v", err)
	}
	var finishes []delegatestore.RunFinished
	for _, event := range events {
		if event.RunFinished != nil {
			finishes = append(finishes, *event.RunFinished)
		}
	}
	return finishes
}

// reports counts the delegate's reports in the parent's transcript.
func (u *unsettledDelegate) reports(t *testing.T) int {
	t.Helper()
	fold, err := attentionfold.Read(transcriptPath(u.s.stateDir, u.s.id), u.s.id)
	if err != nil {
		t.Fatalf("read parent attention: %v", err)
	}
	return len(fold.Order)
}

func TestDelegateFinalizationRetrySettlesOnceTheJournalTakesIt(t *testing.T) {
	t.Parallel()
	for _, kind := range []delegatestore.EventKind{
		delegatestore.EventDelegateTerminalPrepared,
		delegatestore.EventDelegateRunFinished,
	} {
		t.Run(string(kind), func(t *testing.T) {
			t.Parallel()
			u := newUnsettledDelegate(t, kind)
			for range 3 {
				before := u.refused.Load()
				u.retry()
				if got := u.refused.Load() - before; got != 1 {
					t.Fatalf("refused settlements in one longest retry delay = %d, want 1", got)
				}
			}
			if got := u.finishes(t); len(got) != 0 {
				t.Fatalf("finishes while the journal refuses = %#v, want none", got)
			}
			assertStartRefused(t, u.s.delegateController, u.delegateID, "before the predecessor's result")

			u.full.Store(false)
			u.retry()
			testwait.Until(t, "the report's acknowledgment", func() bool {
				return len(delegateAggregateSnapshot(t, u.s.delegateController, u.delegateID).PendingDeliveries) == 0
			})
			u.retry()
			finishes := u.finishes(t)
			if len(finishes) != 1 || finishes[0].Outcome.Status != delegatestore.OutcomeCompleted || finishes[0].Disposition != delegatestore.DispositionReported {
				t.Fatalf("finishes = %#v, want the run's own completed report once", finishes)
			}
			aggregate := delegateAggregateSnapshot(t, u.s.delegateController, u.delegateID)
			if aggregate.Phase != delegatestore.PhaseIdle || aggregate.CurrentRunOpen {
				t.Fatalf("aggregate = %#v, want the generation settled", aggregate)
			}
			if got := u.reports(t); got != 1 {
				t.Fatalf("reports in the parent's transcript = %d, want 1", got)
			}
			assertStartAdmitted(t, u.s.delegateController, u.delegateID, "after the retry settled its predecessor")
		})
	}
}

// However long the journal refuses the result, the run's end warns once, and
// with the refusal itself.
func TestDelegateFinalizationRetryWarnsOnceWithTheRefusal(t *testing.T) {
	t.Parallel()
	for _, kind := range []delegatestore.EventKind{
		delegatestore.EventDelegateTerminalPrepared,
		delegatestore.EventDelegateRunFinished,
	} {
		t.Run(string(kind), func(t *testing.T) {
			t.Parallel()
			u := newUnsettledDelegate(t, kind)
			for range 3 {
				u.retry()
			}
			warnings := drainWarningEvents(u.child.Events())
			if len(warnings) != 1 || !strings.Contains(warnings[0].Message, syscall.ENOSPC.Error()) {
				t.Fatalf("warnings = %+v, want one that carries %q", warnings, syscall.ENOSPC)
			}
		})
	}
}

// Attention the run left waits for the finish: while the journal refuses that,
// no retry tries to wake the delegate for it, and the retry that settles does.
func TestDelegateFinalizationRetryArmsRemainingAttentionOnceSettled(t *testing.T) {
	t.Parallel()
	u := newUnsettledDelegate(t, delegatestore.EventDelegateTerminalPrepared, delegatestore.EventDelegateAttentionQueued)
	// The attention reached the journal before the disk filled up; its wake did
	// not.
	const attentionID = "attention:waiting"
	u.full.Store(false)
	if appended, err := u.child.appendDelegateNotificationDurably(attentionID, "inspect"); err != nil || !appended {
		t.Fatalf("append attention = %t, %v", appended, err)
	}
	u.full.Store(true)
	drainWarningEvents(u.child.Events())
	for range 3 {
		before := u.refused.Load()
		u.retry()
		if got := u.refused.Load() - before; got != 1 {
			t.Fatalf("refused batches in one longest retry delay = %d, want the finish alone", got)
		}
	}
	if got := drainWarningEvents(u.child.Events()); len(got) != 0 {
		t.Fatalf("warnings over three retries = %+v, want none", got)
	}

	u.full.Store(false)
	u.retry()
	c := u.s.delegateController
	testwait.Until(t, "the remaining attention's wake", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		_, resolved := c.durable[u.delegateID].ResolvedAttention[attentionID]
		return resolved || c.delegateAttentionCommittedLocked(u.delegateID, attentionID)
	})
}

func TestDelegateFinalizationRetryYieldsToAStop(t *testing.T) {
	t.Parallel()
	u := newUnsettledDelegate(t, delegatestore.EventDelegateTerminalPrepared)
	u.full.Store(false)
	stop, _, plans, err := u.s.delegateController.StopSubtreeAndDrive(context.Background(), rootDelegateActor(u.s.id), u.delegateID)
	if err != nil {
		t.Fatalf("StopSubtreeAndDrive: %v", err)
	}
	if err := u.s.executeDelegateMutationPlans(plans); err != nil {
		t.Fatalf("execute the stop's plans: %v", err)
	}
	select {
	case <-stop.done:
	case <-time.After(30 * time.Second):
		t.Fatal("the stop never completed")
	}
	u.retry()
	if got := u.finishes(t); len(got) != 1 || got[0].Outcome.Status != delegatestore.OutcomeStopped {
		t.Fatalf("finishes = %#v, want the stop's alone", got)
	}
}

func TestDelegateFinalizationRetryEndsWithItsSession(t *testing.T) {
	t.Parallel()
	u := newUnsettledDelegate(t, delegatestore.EventDelegateTerminalPrepared)
	u.s.Close()
	finishes, refused := u.finishes(t), u.refused.Load()
	u.full.Store(false)
	u.retry()
	if got := u.finishes(t); len(got) != len(finishes) || u.refused.Load() != refused {
		t.Fatalf("finishes after close = %#v, want the closed session's %#v", got, finishes)
	}
}

func TestDelegateFinalizationRetryKeepsAPrivateCompletionPrivate(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response {
			return quietYieldResponse("attention-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
	})
	clock := agenttest.NewFakeClock()
	root := restoreSupervisionRoot(t, fixture, clock)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)
	ended := make(chan struct{})
	updateSessionTestConfig(sub.sess, func(cfg *testConfig) {
		cfg.subagentAfterFinalStatePublish = func(*subagent) { close(ended) }
	})
	c := root.delegateController
	var full atomic.Bool
	full.Store(true)
	c.mu.Lock()
	c.appendFault = func(events []delegatestore.Event) error {
		if full.Load() && slices.ContainsFunc(events, func(e delegatestore.Event) bool { return e.Kind == delegatestore.EventDelegateRunFinished }) {
			return syscall.ENOSPC
		}
		return nil
	}
	c.mu.Unlock()
	armStableSupervisionAttention(t, sub, "attention:private", "inspect")
	<-ended
	sub.mu.Lock()
	done := sub.done
	sub.mu.Unlock()
	<-done
	before := delegateAggregateSnapshot(t, c, fixture.delegateID)
	if !before.CurrentRunOpen {
		t.Fatalf("aggregate = %#v, want the generation still open", before)
	}

	full.Store(false)
	clock.Advance(backoff.MaxDelay)
	clock.Drain()
	after := delegateAggregateSnapshot(t, c, fixture.delegateID)
	finished := latestDelegateControllerRunFinished(t, c, fixture.delegateID)
	if after.CurrentRunOpen || after.Generation != before.Generation || len(after.PendingAttention) != 0 ||
		finished.Disposition != delegatestore.DispositionCompletedNoAction || finished.DeliveryID != "" {
		t.Fatalf("finished = %#v aggregate = %#v, want the private completion", finished, after)
	}
}

// finalizingDelegate is a stable delegate whose first generation is held
// part-way through its finalize tail: its result is being handed to its
// parent and the controller has not yet released the delegate for a start.
// release lets it finish.
type finalizingDelegate struct {
	s          *Session
	delegateID string
	child      *subagent
	release    func()
}

// holdDelegateFinalizing starts a delegate and holds its first generation in
// that window: the parent's delivery hook runs while the tail announces the
// generation, before it releases the finalization, so holding it there pins
// the window with no timing.
func holdDelegateFinalizing(t *testing.T) finalizingDelegate {
	t.Helper()
	return holdDelegateTail(t, holdAtResultDelivery)
}

// tailHoldPoint is where holdDelegateTail pins a delegate's finalize tail.
type tailHoldPoint int

const (
	// holdAtResultDelivery pins the tail while it hands the result to the
	// parent.
	holdAtResultDelivery tailHoldPoint = iota
	// holdBeforeAnnouncement pins the tail after the child stopped
	// finalizing locally, before it announces anything.
	holdBeforeAnnouncement
)

// holdDelegateTail starts a delegate and holds its first generation's
// finalize tail at the given point, with no timing.
func holdDelegateTail(t *testing.T, at tailHoldPoint) finalizingDelegate {
	t.Helper()
	held, hold := make(chan struct{}), make(chan struct{})
	var holdOnce, releaseOnce sync.Once
	var childMu sync.Mutex
	var child *subagent
	pin := func() {
		holdOnce.Do(func() {
			close(held)
			<-hold
		})
	}
	s := newRealDelegateRoot(t, nil, func(cfg *SessionConfig) {
		cfg.testOnly.subagentAfterFinalStatePublish = func(a *subagent) {
			childMu.Lock()
			child = a
			childMu.Unlock()
		}
		switch at {
		case holdAtResultDelivery:
			cfg.testOnly.delegateDeliveryClassified = func(*Session, bool) { pin() }
		case holdBeforeAnnouncement:
			cfg.testOnly.subagentBeforeGenerationAnnounced = func(*subagent) { pin() }
		}
	})
	release := func() { releaseOnce.Do(func() { close(hold) }) }
	// Cleanups run last-registered first: the held finalize path is let go
	// before the session closes.
	t.Cleanup(release)
	receipt := createRealDelegate(t, s, "Find the race.", "settle-race")
	select {
	case <-held:
	case <-time.After(30 * time.Second):
		t.Fatal("the delegate never reached its finalize path")
	}
	childMu.Lock()
	defer childMu.Unlock()
	return finalizingDelegate{s: s, delegateID: receipt.DelegateID, child: child, release: release}
}

// A send issued the moment the parent is handed a finished generation's
// result, while the child's finalize tail is still announcing it, waits out
// the tail's release and is taken. Before, it was refused (target_busy), or
// earlier still recorded as a failed start, though the parent had just been
// told the delegate was done.
func TestDelegateSendAtTheResultIsTaken(t *testing.T) {
	t.Parallel()
	for _, wait := range []int{0, 60_000} {
		held := holdDelegateFinalizing(t)
		before := delegateAggregateSnapshot(t, held.s.delegateController, held.delegateID)
		waiting := make(chan struct{})
		var waitingOnce sync.Once
		updateSessionTestConfig(held.s, func(cfg *testConfig) {
			cfg.delegateSendAwaitingFinalization = func() { waitingOnce.Do(func() { close(waiting) }) }
		})
		args := map[string]any{"to": held.delegateID, "content": "Is drain ordering fine?"}
		if wait > 0 {
			args["max_wait_ms"] = wait
		}
		result := make(chan tool.ExecResult, 1)
		go func() {
			result <- executeDelegateTool(context.Background(), held.s, "call_send", "delegate_send", args)
		}()
		select {
		case <-waiting:
			held.release()
		case res := <-result:
			t.Fatalf("max_wait_ms %d: the send returned %q (error %v) without waiting for the release", wait, res.Output, res.IsError)
		case <-time.After(30 * time.Second):
			t.Fatal("the send never reached its wait")
		}
		var res tool.ExecResult
		select {
		case res = <-result:
		case <-time.After(30 * time.Second):
			t.Fatal("the send never finished after the release")
		}
		if !sendTaken(res) {
			t.Fatalf("max_wait_ms %d: the send at the result = %q (error %v), want it taken", wait, res.Output, res.IsError)
		}
		if got := delegateAggregateSnapshot(t, held.s.delegateController, held.delegateID).Generation; got != before.Generation+1 {
			t.Fatalf("max_wait_ms %d: generation after the taken send = %d, want %d", wait, got, before.Generation+1)
		}
	}
}

// A tail that never releases can't hang a send: past the wait ceiling the
// send is refused cleanly, committing nothing and leaving the delegate's
// latest outcome as its run reported it.
func TestDelegateSendThatOutwaitsTheReleaseIsARefusal(t *testing.T) {
	t.Parallel()
	for _, wait := range []int{0, 60_000} {
		held := holdDelegateFinalizing(t)
		ceiling := 50 * time.Millisecond
		updateSessionTestConfig(held.s, func(cfg *testConfig) { cfg.delegateFinalizationWaitCeiling = &ceiling })
		before := delegateAggregateSnapshot(t, held.s.delegateController, held.delegateID)
		args := map[string]any{"to": held.delegateID, "content": "Is drain ordering fine?"}
		if wait > 0 {
			args["max_wait_ms"] = wait
		}
		res := executeDelegateTool(context.Background(), held.s, "call_send", "delegate_send", args)
		if !res.IsError || !strings.Contains(res.Output, "target_busy") {
			t.Fatalf("max_wait_ms %d: a send past the ceiling = %q (error %v), want a target_busy refusal", wait, res.Output, res.IsError)
		}
		assertDelegateUnchanged(t, held.s.delegateController, held.delegateID, before, fmt.Sprintf("max_wait_ms %d: the refused send", wait))
		held.release()
	}
}

// A send waiting for the release gives up when its caller does, with the
// caller's own error, and commits nothing.
func TestDelegateSendWaitingForTheReleaseStopsWithItsContext(t *testing.T) {
	t.Parallel()
	held := holdDelegateFinalizing(t)
	defer held.release()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	updateSessionTestConfig(held.s, func(cfg *testConfig) { cfg.delegateSendAwaitingFinalization = cancel })
	before := delegateAggregateSnapshot(t, held.s.delegateController, held.delegateID)
	res := executeDelegateTool(ctx, held.s, "call_send", "delegate_send", map[string]any{"to": held.delegateID, "content": "Is drain ordering fine?"})
	if !res.IsError || !strings.Contains(res.Output, context.Canceled.Error()) {
		t.Fatalf("a cancelled waiting send = %q (error %v), want the cancellation", res.Output, res.IsError)
	}
	assertDelegateUnchanged(t, held.s.delegateController, held.delegateID, before, "the cancelled send")
}

// A client that sends as soon as it sees the delegate go idle
// (DELEGATE_UPDATED, from the real finalize tail) is taken: the idle snapshot
// goes out as the tail announces the generation, and the send waits out the
// release that follows.
func TestDelegateSendOnTheIdleEventIsTaken(t *testing.T) {
	t.Parallel()
	held := holdDelegateFinalizing(t)
	before := delegateAggregateSnapshot(t, held.s.delegateController, held.delegateID)
	result := make(chan tool.ExecResult, 1)
	stream := held.s.Events()
	go func() {
		for ev := range stream {
			if data, ok := ev.Data.(events.DelegateUpdatedData); ok && data.DelegateID == held.delegateID && data.Lifecycle == string(delegateLifecycleIdle) {
				result <- executeDelegateTool(context.Background(), held.s, "call_send", "delegate_send", map[string]any{"to": held.delegateID, "content": "Is drain ordering fine?"})
				return
			}
		}
	}()
	held.release()
	var res tool.ExecResult
	select {
	case res = <-result:
	case <-time.After(30 * time.Second):
		t.Fatal("no send followed the idle event")
	}
	if !sendTaken(res) {
		t.Fatalf("the send on the idle event = %q (error %v), want it taken", res.Output, res.IsError)
	}
	if got := delegateAggregateSnapshot(t, held.s.delegateController, held.delegateID).Generation; got != before.Generation+1 {
		t.Fatalf("generation after the send = %d, want %d", got, before.Generation+1)
	}
}
