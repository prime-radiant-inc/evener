package agent

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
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
	client := llm.NewClient()
	client.Register(&agenttest.ScriptedAdapter{Provider: "openai", Responder: func(llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	}})
	workspace := realTempDirForTest(t)
	ended := make(chan *subagent, 1)
	s, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(workspace), SessionConfig{
		StateDir:         realTempDirForTest(t),
		MaxSubagentDepth: 2,
		ForceRealIO:      true,
		clock:            u.clock,
		testOnly: testConfig{
			skipGitSnapshot:                true,
			minimalSystemPrompt:            true,
			sandboxProber:                  bwrapCapableProber(workspace),
			subagentAfterFinalStatePublish: func(a *subagent) { ended <- a },
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(s.Close)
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
	create := executeDelegateTool(context.Background(), s, "call_create", "delegate", map[string]any{"prompt": "Find the race.", "name": "unsettled"})
	var receipt delegateCreateResult
	if err := json.Unmarshal([]byte(create.Output), &receipt); err != nil || receipt.DelegateID == "" {
		t.Fatalf("delegate receipt %q names no delegate: %v", create.Output, err)
	}
	u.delegateID = receipt.DelegateID
	child := <-ended
	u.child = child.sess
	child.mu.Lock()
	done := child.done
	child.mu.Unlock()
	<-done
	return u
}

// retry lets one longest retry delay pass and waits for what it started.
func (u *unsettledDelegate) retry() {
	u.clock.Advance(jobNotificationRetryMaxDelay)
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
	fold, err := readDelegateAttentionFold(transcriptPath(u.s.stateDir, u.s.id), u.s.id)
	if err != nil {
		t.Fatalf("read parent attention: %v", err)
	}
	return len(fold.order)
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
	// TRIPWIRE: a hang guard only; nothing the stop waits for is still running.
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
	clock.Advance(jobNotificationRetryMaxDelay)
	clock.Drain()
	after := delegateAggregateSnapshot(t, c, fixture.delegateID)
	finished := latestDelegateControllerRunFinished(t, c, fixture.delegateID)
	if after.CurrentRunOpen || after.Generation != before.Generation || len(after.PendingAttention) != 0 ||
		finished.Disposition != delegatestore.DispositionCompletedNoAction || finished.DeliveryID != "" {
		t.Fatalf("finished = %#v aggregate = %#v, want the private completion", finished, after)
	}
}
