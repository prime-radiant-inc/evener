package agent

import (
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

// TestNewSubagentManager_DefaultLimit covers the default limit.
func TestNewSubagentManager_DefaultLimit(t *testing.T) {
	t.Parallel()
	var cfg SessionConfig
	cfg.applyDefaults()
	if cfg.MaxRetainedTerminal != defaultMaxRetainedTerminal {
		t.Fatalf("limit = %d, want %d", cfg.MaxRetainedTerminal, defaultMaxRetainedTerminal)
	}
}

// TestNewSubagentManager_CustomLimit covers the custom limit.
func TestNewSubagentManager_CustomLimit(t *testing.T) {
	t.Parallel()
	cfg := SessionConfig{MaxRetainedTerminal: 100}
	cfg.applyDefaults()
	if cfg.MaxRetainedTerminal != 100 {
		t.Fatalf("limit = %d, want 100", cfg.MaxRetainedTerminal)
	}
}

// TestSubagentManager_HasRunningChildren covers every liveness state the
// idle-release pre-gate probes: a restored-idle record has no runner channel
// and must read as quiet (nil done is the steady state, not liveness), an
// open runner is busy, a closed runner is quiet, the running/driving/finalizing
// flags are busy even with a closed channel, and a pending reconstruction is
// busy even with no records at all.
func TestSubagentManager_HasRunningChildren(t *testing.T) {
	t.Parallel()
	m := newSubagentManager(nil)
	if m.hasRunningChildren() {
		t.Fatal("empty manager reported busy")
	}

	// A restored-idle record: no runner channel ever assigned.
	m.track(&subagent{id: "restored-idle"})
	if m.hasRunningChildren() {
		t.Fatal("restored-idle record (nil done) reported busy; nil done is the steady state, not liveness")
	}

	// A finished runner reads quiet.
	closed := make(chan struct{})
	close(closed)
	m.track(&subagent{id: "finished", done: closed})
	if m.hasRunningChildren() {
		t.Fatal("closed runner reported busy")
	}

	// An executing runner reads busy.
	m.track(&subagent{id: "running", done: make(chan struct{})})
	if !m.hasRunningChildren() {
		t.Fatal("open runner reported quiet")
	}
	m.remove("running")

	// Drive and finalization flags read busy even with the runner closed.
	m.track(&subagent{id: "driving", done: closed, driving: true})
	if !m.hasRunningChildren() {
		t.Fatal("driving record reported quiet")
	}
	m.remove("driving")
	m.track(&subagent{id: "finalizing", done: closed, finalizing: true})
	if !m.hasRunningChildren() {
		t.Fatal("finalizing record reported quiet")
	}
	m.remove("finalizing")

	// A pending reconstruction reads busy even with no records at all.
	if _, _, leader, err := m.beginReconstruction("being-restored"); !leader || err != nil {
		t.Fatalf("beginReconstruction = leader:%v err:%v", leader, err)
	}
	if !m.hasRunningChildren() {
		t.Fatal("pending reconstruction reported quiet")
	}
}

// TestSubagentManager_Sessions covers the sessions accessor.
func TestSubagentManager_Sessions_Empty(t *testing.T) {
	t.Parallel()
	m := newSubagentManager(nil)
	sessions := m.sessions()
	if len(sessions) != 0 {
		t.Fatalf("expected 0 sessions, got %d", len(sessions))
	}
}
