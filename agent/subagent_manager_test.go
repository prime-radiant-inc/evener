package agent

import (
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/llm"
)

// cleanupCountingEnv wraps an ExecutionEnvironment and counts Cleanup() calls. A
// session calls env.Cleanup() exactly once when it Closes, so this lets a test prove
// a session was Closed without holding a reference to it.
type cleanupCountingEnv struct {
	execenv.ExecutionEnvironment
	cleanups atomic.Int32
}

func (e *cleanupCountingEnv) Cleanup() {
	e.cleanups.Add(1)
	e.ExecutionEnvironment.Cleanup()
}

func (e *cleanupCountingEnv) count() int32 { return e.cleanups.Load() }

// spawnCompletedChild spawns a non-blocking child that completes immediately and
// waits for its result, returning the child's agent_id. The session's adapter must
// supply a finalResponse step for the child's single run.
func spawnCompletedChild(t *testing.T, sess *Session, callPrefix, task string) string {
	t.Helper()
	_ = callPrefix
	agentID := spawnRuntimeAgent(t, sess, delegateArgs{Task: task})
	waitForRuntimeSubagent(t, sess, agentID)
	return agentID
}

// countTracked returns how many child records the manager currently holds.
func countTracked(m *subagentManager) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.children.Len()
}

// trackSyntheticChild tracks a hand-built child record. status is always a run
// outcome (running|completed|failed|cancelled); closed/closeTimedOut are the close
// flags. A closed record keeps the outcome it finished with.
func trackSyntheticChild(t *testing.T, sess *Session, id string, status SubagentStatus, closed, consumed bool, endedAt time.Time, closeTimedOut bool) {
	t.Helper()
	child, err := NewSession(sess.client, NewOpenAIProfile("gpt-5.2"), sess.env, SessionConfig{MaxSubagentDepth: 1})
	if err != nil {
		t.Fatalf("trackSyntheticChild NewSession: %v", err)
	}
	ended := endedAt
	sub := &subagent{
		id:             id,
		sess:           child,
		status:         status,
		closed:         closed,
		resultConsumed: consumed,
		closeTimedOut:  closeTimedOut,
	}
	if !endedAt.IsZero() {
		sub.endedAt = &ended
	}
	sess.subagents.track(sub)
}

// TestParentClose_DrainsAll asserts the parent Session.Close path drains and closes
// every child — including a retained closed record — clearing the map. drainForClose
// collects under the manager mutex and the caller closes children OUTSIDE it; this
// test verifies that path still works with retained closed records present.
//
// Load-bearing: if drainForClose left retained records behind, the post-close map
// would be non-empty.
func TestParentClose_DrainsAll(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("drained child") }))
	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
	})
	if err != nil {
		t.Fatal(err)
	}

	// A real child plus a hand-built closed record.
	agentID := spawnCompletedChild(t, sess, "c1", "do work")
	if got := sess.getSub(agentID); got == nil {
		t.Fatal("precondition: completed child must be retained before parent close")
	}
	trackSyntheticChild(t, sess, "closed-retained", SubagentCompleted, true, false, time.Now().UTC(), false)
	if got := sess.getSub("closed-retained"); got == nil {
		t.Fatal("precondition: closed child record must be retained before parent close")
	}

	sess.Close()

	if n := countTracked(sess.subagents); n != 0 {
		t.Errorf("parent close must drain all records (incl. retained closed); %d remain", n)
	}
	if got := sess.getSub(agentID); got != nil {
		t.Errorf("retained closed record must be drained on parent close; still present: %+v", got)
	}
	if got := sess.getSub("closed-retained"); got != nil {
		t.Errorf("synthetic closed record must be drained on parent close; still present: %+v", got)
	}
}

// TestNewSubagentManagerCapPinsDefault2048 pins the retained-terminal default at
// 2048 and the explicit override in the session configuration.
func TestNewSubagentManagerCapPinsDefault2048(t *testing.T) {
	t.Parallel()
	var cfg SessionConfig
	cfg.applyDefaults()
	if cfg.MaxRetainedTerminal != 2048 {
		t.Fatalf("default cap = %d, want 2048", cfg.MaxRetainedTerminal)
	}
	cfg = SessionConfig{MaxRetainedTerminal: 7}
	cfg.applyDefaults()
	if cfg.MaxRetainedTerminal != 7 {
		t.Fatalf("explicit cap = %d, want 7", cfg.MaxRetainedTerminal)
	}
}

// countsTowardCap reports whether a record occupies a retention slot: a terminal
// record (completed|failed|cancelled) whose close has not timed out. running
// children and close-timed-out records never count, so they cannot deadlock
// spawns. A closed record DOES count (it is terminal history) but is reclaimed
// first by the GC.
func countsTowardCap(status SubagentStatus, closeTimedOut bool) bool {
	return terminalStatus(status) && !closeTimedOut
}

// retentionState is a per-sub snapshot taken under that sub's mutex, used by the
// cap GC so it never holds a sub.mu across the manager-level bookkeeping loop.
type retentionState struct {
	id          string
	status      SubagentStatus
	consumed    bool
	endedAt     time.Time
	closed      bool
	reclaimable bool // closed, or a consumed terminal run — safe to evict
}

// reserveSlot enforces the retained-terminal cap before a new child is tracked.
// Counting only terminal records (countsTowardCap), it GCs reclaimable records —
// closed first, then consumed completed|failed|cancelled — oldest by endedAt, until
// the terminal count drops below the cap. If the count is still at the cap with no
// reclaimable record left (every counted record holds an unconsumed result), it
// returns an error naming the remedy and reclaims nothing.
//
// It returns the evicted records so the CALLER can close their child Sessions
// OUTSIDE the manager mutex (a consumed terminal child's Session is still live; an
// already-closed one closes idempotently) — the manager mutex must never be held
// while a child Session closes. The mutex is the outer lock; each sub.mu is taken
// only briefly to snapshot, never held across the loop.
func (m *subagentManager) reserveSlot(limit int) (evicted []*subagent, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	states := make([]retentionState, 0, m.children.Len())
	counted := 0
	for id, sub := range m.children.All() {
		sub.mu.Lock()
		status := sub.status
		consumed := sub.resultConsumed
		closed := sub.closed
		closeTimedOut := sub.closeTimedOut
		var endedAt time.Time
		if sub.endedAt != nil {
			endedAt = *sub.endedAt
		}
		sub.mu.Unlock()
		if !countsTowardCap(status, closeTimedOut) {
			continue
		}
		counted++
		states = append(states, retentionState{
			id:          id,
			status:      status,
			consumed:    consumed,
			endedAt:     endedAt,
			closed:      closed,
			reclaimable: closed || consumed,
		})
	}

	if counted < limit {
		return nil, nil
	}

	// Reclaim oldest-first, closed before consumed-terminal, until below the cap.
	reclaimable := make([]retentionState, 0, len(states))
	for _, st := range states {
		if st.reclaimable {
			reclaimable = append(reclaimable, st)
		}
	}
	slices.SortFunc(reclaimable, func(a, b retentionState) int {
		if a.closed != b.closed {
			if a.closed {
				return -1 // closed records evicted before consumed terminal ones
			}
			return 1
		}
		return a.endedAt.Compare(b.endedAt)
	})

	need := counted - limit + 1 // free enough to leave room for the new child
	if len(reclaimable) < need {
		return nil, fmt.Errorf("retained delegate limit reached (%d): finished delegate sessions are still finalizing; retry after job records finish before spawning another delegate", limit)
	}
	for i := range need {
		id := reclaimable[i].id
		evicted = append(evicted, m.children.Get(id))
		m.children.Remove(id)
	}
	return evicted, nil
}

// terminalStatus reports whether a status is a finished run outcome
// (completed|failed|cancelled|exhausted) — one with a result to surface.
func terminalStatus(status SubagentStatus) bool {
	return status.IsTerminal()
}

// Parent close joins in-flight child reconstructions through
// waitForReconstructions. Other joins in the close path also hold Close open for
// as long as a restore runs, so only a direct call shows whether this one waits.
func TestSubagentManagerWaitForReconstructionsBlocksUntilPendingFinishes(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newSubagentManager(nil)
		_, pending, leader, err := m.beginReconstruction("child")
		if err != nil || !leader {
			t.Fatalf("beginReconstruction = leader:%v err:%v, want leader", leader, err)
		}

		m.drainForClose()
		var returned atomic.Bool
		go func() {
			m.waitForReconstructions()
			returned.Store(true)
		}()
		// Every goroutine in the bubble is blocked: the waiter can only be
		// parked on the pending reconstruction.
		synctest.Wait()
		if returned.Load() {
			t.Fatal("waitForReconstructions returned while a reconstruction was pending")
		}

		m.finishReconstruction("child", pending, nil, nil)
		synctest.Wait()
		if !returned.Load() {
			t.Fatal("waitForReconstructions did not return after the reconstruction finished")
		}
	})
}

func TestSubagentManagerWaitForReconstructionsReturnsWhenNothingPending(t *testing.T) {
	t.Parallel()
	m := newSubagentManager(nil)
	m.waitForReconstructions()

	_, pending, _, err := m.beginReconstruction("child")
	if err != nil {
		t.Fatalf("beginReconstruction: %v", err)
	}
	m.finishReconstruction("child", pending, nil, nil)
	m.waitForReconstructions()
}
