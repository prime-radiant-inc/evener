package agent

import (
	"path/filepath"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// A generation started for attention whose launch fails while the journal
// refuses its end is settled once the journal takes writes again. The attention
// it was started for is still queued and gets the next generation.
func TestDelegateAttentionLaunchFailureSettlesOnceTheJournalTakesIt(t *testing.T) {
	t.Parallel()
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response {
			return quietYieldResponse("attention-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
	})
	clk := agenttest.NewFakeClock()
	root := restoreSupervisionRoot(t, fixture, clk)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)
	c := root.delegateController

	// The delegate's lane is gone once its generation is committed, so the
	// launch does not revalidate it.
	setLane := func(isolation, dir string) {
		c.mu.Lock()
		defer c.mu.Unlock()
		descriptor := &c.durable[fixture.delegateID].Descriptor
		descriptor.Isolation, descriptor.WorkingDir = isolation, dir
	}
	missing := filepath.Join(t.TempDir(), "gone")
	var laneGone atomic.Bool
	laneGone.Store(true)
	updateSessionTestConfig(root, func(cfg *testConfig) {
		cfg.delegateAttentionStartCommitted = func(*subagent) {
			if laneGone.Load() {
				setLane("worktree", missing)
			}
		}
	})
	finishes := func() []delegatestore.RunFinished {
		t.Helper()
		events, err := delegatestore.ReadEvents(delegateResourceStorePath(root.stateDir, root.id))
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
	before := len(finishes())
	heal := refuseDelegateEvents(c, delegatestore.EventDelegateRunFinished)

	armStableSupervisionAttention(t, sub, "attention:launch", "inspect once launched")
	testwait.Until(t, "the refused end of the failed launch", func() bool {
		return c.finalizationRecoveryHolds(fixture.delegateID)
	})
	open := delegateAggregateSnapshot(t, c, fixture.delegateID)
	for range 3 {
		clk.Advance(backoff.MaxDelay)
		clk.Drain()
	}
	if got := finishes(); len(got) != before {
		t.Fatalf("finishes while the journal refuses = %#v, want none for the failed launch", got[before:])
	}

	laneGone.Store(false)
	setLane("", fixture.workspace)
	heal()
	testwait.Until(t, "the finishes of the failed launch and of the attention", func() bool {
		if !delegateAggregateSnapshot(t, c, fixture.delegateID).CurrentRunOpen || c.finalizationRecoveryHolds(fixture.delegateID) {
			clk.Advance(backoff.MaxDelay)
			clk.Drain()
		}
		return len(finishes()) >= before+2
	})
	waitForStableSupervisionRun(t, root, fixture.childID)
	got := finishes()[before:]
	if len(got) != 2 || got[0].Generation != open.Generation || got[0].Outcome.Status != delegatestore.OutcomeFailed {
		t.Fatalf("finishes = %#v, want generation %d failed once, then the attention's own", got, open.Generation)
	}
	if got[1].Generation != open.Generation+1 || got[1].Disposition != delegatestore.DispositionCompletedNoAction {
		t.Fatalf("attention finish = %#v, want the next generation's private no-action", got[1])
	}
	if pending, err := sub.sess.pendingDelegateAttentionIDs(); err != nil || len(pending) != 0 {
		t.Fatalf("pending attention = %v, %v; want it presented", pending, err)
	}
}
