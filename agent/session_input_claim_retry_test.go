package agent

import (
	"context"
	"sync/atomic"
	"syscall"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/appwire"
)

// claimRetryHarness is a served session on a fake clock whose client-mutation
// writes can be refused, with one accepted input the refused claim leaves
// pending.
type claimRetryHarness struct {
	sess  *Session
	clock *agenttest.FakeClock
	wakes *atomic.Int64
	full  *atomic.Bool
	// run is the serve loop's probe for this input's path.
	run func() (ran, announced bool)
}

func newClaimRetryHarness(t *testing.T, queued bool) *claimRetryHarness {
	t.Helper()
	h := &claimRetryHarness{
		sess: newTestSessionForEnvctx(t), clock: agenttest.NewFakeClock(),
		wakes: new(atomic.Int64), full: new(atomic.Bool),
	}
	s := h.sess
	s.clock = h.clock
	serveSessionWithMutationStore(t, s)
	input := []appwire.InputItem{{Type: "text", Text: "run me"}}
	var err error
	if queued {
		_, err = s.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "input", Input: input})
	} else {
		_, err = s.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: "input", Input: input})
	}
	if err != nil {
		t.Fatalf("accept input: %v", err)
	}
	wake := func() { h.wakes.Add(1) }
	if queued {
		s.SetPendingUserInputWakeFunc(wake)
	} else {
		s.SetClientMutationStartWakeFunc(wake)
	}
	// Installing a wake announces input that is already accepted.
	h.wakes.Store(0)
	s.clientMutations.faults.BeforeEffectSnapshotRename = func() error {
		if h.full.Load() {
			return syscall.ENOSPC
		}
		return nil
	}
	h.run = func() (bool, bool) {
		announced := false
		if queued {
			_, ran, _ := s.ProcessPendingUserInput(context.Background(), func(string) { announced = true })
			return ran, announced
		}
		_, ran, _ := s.ProcessClientMutationStart(context.Background(), func(_ string, phase ClientMutationStartPhase) {
			announced = announced || phase == ClientMutationStartClaimed
		})
		return ran, announced
	}
	return h
}

func (h *claimRetryHarness) refuse(t *testing.T) {
	t.Helper()
	if ran, announced := h.run(); ran || announced {
		t.Fatalf("input whose claim was not stored: ran=%v announced=%v", ran, announced)
	}
}

func forEachClaimPath(t *testing.T, test func(*testing.T, *claimRetryHarness)) {
	t.Helper()
	for name, queued := range map[string]bool{"start": false, "queued": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			test(t, newClaimRetryHarness(t, queued))
		})
	}
}

func TestInputClaimRefusedByStorageIsRetriedUntilItRuns(t *testing.T) {
	t.Parallel()
	forEachClaimPath(t, func(t *testing.T, h *claimRetryHarness) {
		h.full.Store(true)
		h.refuse(t)
		for attempt := range 8 {
			// A second probe inside the pause shares the armed retry.
			h.refuse(t)
			if len(h.sess.retirementInputBlockers()) == 0 {
				t.Fatal("a session with accepted input pending may retire")
			}
			before := h.wakes.Load()
			delay := backoffDelay(attempt, jobNotificationRetryInitialDelay, jobNotificationRetryMaxDelay)
			h.clock.Advance(delay - 1)
			h.clock.Drain()
			if got := h.wakes.Load(); got != before {
				t.Fatalf("attempt %d woke before its pause of %v ended", attempt, delay)
			}
			h.clock.Advance(1)
			h.clock.Drain()
			if got := h.wakes.Load(); got != before+1 {
				t.Fatalf("attempt %d: %d wakes after a pause of %v, want 1", attempt, got-before, delay)
			}
			h.refuse(t)
		}

		h.full.Store(false)
		if ran, announced := h.run(); !ran || !announced {
			t.Fatalf("input after storage recovered: ran=%v announced=%v", ran, announced)
		}
		before := h.wakes.Load()
		h.clock.Advance(10 * jobNotificationRetryMaxDelay)
		h.clock.Drain()
		if got := h.wakes.Load(); got != before {
			t.Fatalf("%d wakes after the input ran, want none", got-before)
		}
		if ran, _ := h.run(); ran {
			t.Fatal("the input ran twice")
		}
	})
}

func TestInputClaimRetryEndsWithItsInput(t *testing.T) {
	t.Parallel()
	ends := map[string]func(*testing.T, *Session){
		"stop": func(t *testing.T, s *Session) {
			if _, err := s.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{ClientMutationID: "stop"}, func() {}); err != nil {
				t.Fatalf("Stop during the pause: %v", err)
			}
		},
		"close": func(_ *testing.T, s *Session) { s.Close() },
	}
	for name, end := range ends {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			forEachClaimPath(t, func(t *testing.T, h *claimRetryHarness) {
				h.full.Store(true)
				h.refuse(t)
				h.full.Store(false)
				end(t, h.sess)
				before := h.wakes.Load()
				h.clock.Advance(10 * jobNotificationRetryMaxDelay)
				h.clock.Drain()
				if got := h.wakes.Load(); got != before {
					t.Fatalf("%d wakes for input that may no longer run, want none", got-before)
				}
			})
		})
	}
}

// A claim whose snapshot reached its final name is committed even when the
// write reports an error. It must not be claimed again.
func TestInputClaimStoredWithAnErrorIsNotClaimedAgain(t *testing.T) {
	t.Parallel()
	forEachClaimPath(t, func(t *testing.T, h *claimRetryHarness) {
		h.sess.clientMutations.faults.AfterEffectSnapshotRename = func() error { return syscall.EIO }
		h.refuse(t)
		h.sess.clientMutations.faults.AfterEffectSnapshotRename = nil
		h.clock.Advance(10 * jobNotificationRetryMaxDelay)
		h.clock.Drain()
		if got := h.wakes.Load(); got != 0 {
			t.Fatalf("%d wakes for a claim that is stored, want none", got)
		}
		h.refuse(t)
	})
}

// A claim acknowledges nothing to a client, so a journal directory that cannot
// be synced does not keep accepted input from its turn.
func TestInputClaimRunsWhenTheJournalDirectoryCannotSync(t *testing.T) {
	t.Parallel()
	forEachClaimPath(t, func(t *testing.T, h *claimRetryHarness) {
		fs := newPowerCutFS()
		fs.failSync(syscall.EIO)
		h.sess.clientMutations.fs = fs
		if ran, announced := h.run(); !ran || !announced {
			t.Fatalf("ran = %t, announced = %t, want the input to run", ran, announced)
		}
		if ran, _ := h.run(); ran {
			t.Fatal("the input ran twice")
		}
	})
}
