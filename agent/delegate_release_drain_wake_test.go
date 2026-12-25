package agent

import (
	"encoding/json"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/llm"
)

// silentRecheckClock is a real clock whose job-tree drain ticker never fires,
// so a parked drain moves only when something wakes it.
type silentRecheckClock struct{ clock.Clock }

type silentTicker struct{ clock.Ticker }

func (silentTicker) C() <-chan time.Time { return nil }

func (c silentRecheckClock) NewTicker(d time.Duration) clock.Ticker {
	ticker := c.Clock.NewTicker(d)
	if d == drainRecheckInterval {
		return silentTicker{ticker}
	}
	return ticker
}

// releaseHolds holds every finished generation between its announcement and
// its release until the drain of the session that owns the delegate has parked
// with no wake pending. From there only the release can move that drain.
type releaseHolds struct {
	mu      sync.Mutex
	byOwner map[*Session]*releaseHold
	// woken holds the owners whose drain was parked when a release came.
	woken   map[*Session]bool
	stopped chan struct{}
}

type releaseHold struct {
	parkedOnce bool
	parked     chan struct{}
}

func (h *releaseHolds) hold(a *subagent, _ delegateLease) {
	c := a.sess.delegateController
	c.mu.Lock()
	owner, _ := c.deliveryReceiverLocked(c.durable[a.sess.owningDelegateID].Descriptor.ParentDelegateID).(*Session)
	c.mu.Unlock()
	hold := &releaseHold{parked: make(chan struct{})}
	h.mu.Lock()
	h.byOwner[owner] = hold
	h.mu.Unlock()
	// The owner's drain may have parked before this hold existed.
	owner.notify()
	select {
	case <-hold.parked:
	case <-h.stopped:
	}
}

func (h *releaseHolds) drainParked(s *Session) {
	h.mu.Lock()
	hold := h.byOwner[s]
	if hold == nil {
		h.mu.Unlock()
		return
	}
	if !hold.parkedOnce {
		// The announcement's wake may still be pending. One more wake merges
		// with it, so the next park has none.
		hold.parkedOnce = true
		h.mu.Unlock()
		s.notify()
		return
	}
	delete(h.byOwner, s)
	h.woken[s] = true
	h.mu.Unlock()
	close(hold.parked)
}

func (h *releaseHolds) wokenDrains() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.woken)
}

// A drain waits for a delegate until the delegate's finished generation is
// released, which can come after the drain has handled the result. The release
// must wake it, whether it is the root's drain or a delegate's own.
func TestDelegateReleaseWakesParkedDrains(t *testing.T) {
	t.Parallel()
	holds := &releaseHolds{
		byOwner: make(map[*Session]*releaseHold),
		woken:   make(map[*Session]bool),
		stopped: make(chan struct{}),
	}
	steps := []func(llm.Request) llm.Response{func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(llm.ToolCallData{
			ID:        "spawn-grandchild",
			Name:      "delegate",
			Arguments: json.RawMessage(`{"prompt":"grandchild task"}`),
			Type:      "function",
		})
	}}
	for range 8 {
		steps = append(steps, func(llm.Request) llm.Response { return agenttest.FinalResponse("done") })
	}
	root := newSession(t, withDir(t.TempDir()), withClock(silentRecheckClock{clock.Real()}), withConfig(SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 2,
		testOnly: testConfig{
			skipGitSnapshot:                  true,
			minimalSystemPrompt:              true,
			noSyncJobStore:                   true,
			subagentBeforeGenerationReleased: holds.hold,
			jobTreeDrainParked:               holds.drainParked,
		},
	}), withSteps(steps...))
	t.Cleanup(func() { close(holds.stopped) })

	allowance := 1
	if result := root.createDelegate(t.Context(), delegateArgs{Task: "delegate once", DelegationAllowance: &allowance}); result.Err != nil {
		t.Fatalf("createDelegate: %v", result.Err)
	}
	drained := make(chan error, 1)
	go func() {
		_, err := root.DrainJobTree(t.Context())
		drained <- err
	}()
	select {
	case err := <-drained:
		if err != nil {
			t.Fatalf("DrainJobTree: %v", err)
		}
	case <-time.After(stallHandshakeTimeout): // TRIPWIRE: scripted delegates finish in milliseconds; only a drain nothing wakes reaches this bound.
		t.Fatalf("a parked drain was never woken; %d drain(s) had parked before a release", holds.wokenDrains())
	}
	if got := holds.wokenDrains(); got != 2 {
		t.Fatalf("drains parked before a release = %d, want the root's and the delegate's own", got)
	}
}
