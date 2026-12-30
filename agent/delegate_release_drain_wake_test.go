package agent

import (
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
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

// heldReleaseTree is a one-shot run whose finished delegates have announced
// their result and wait for the test to release them. Its tests run in a
// synctest bubble.
type heldReleaseTree struct {
	adapter *messagingAdapter
	root    *Session
	// quietRow leaves a finished delegate's delegate an attention row that a
	// stop quieted: it stays queued, and nothing drives the delegate for it.
	quietRow bool
	// beforeScan and parked observe the drains of sessions with a live shell.
	beforeScan func()
	parked     atomic.Int32
	mu         sync.Mutex
	held       []chan struct{}
}

func newHeldReleaseTree(t *testing.T, markers ...string) *heldReleaseTree {
	t.Helper()
	tree := &heldReleaseTree{adapter: newMessagingAdapter(markers...), beforeScan: func() {}}
	env := newHeldJobEnvironment(t.TempDir())
	stopped := make(chan struct{})
	tree.root = newMessagingRootIn(t, tree.adapter, env, func(cfg *SessionConfig) {
		cfg.TurnEndsProcess = true
		cfg.clock = silentRecheckClock{clock.Real()}
		cfg.testOnly.subagentBeforeGenerationReleased = func(a *subagent, lease delegateLease) {
			if tree.quietRow && a.stableDescriptor.ParentDelegateID != "" {
				c := a.sess.delegateController
				c.mu.Lock()
				_, err := c.appendLocked(
					attentionQueuedEvent(lease.delegateID, "quiet", true),
					attentionHeldEvent(lease.delegateID, "quiet", lease.generation),
				)
				c.mu.Unlock()
				if err != nil {
					t.Errorf("queue the quiet row: %v", err)
				}
			}
			letGo := make(chan struct{})
			tree.mu.Lock()
			tree.held = append(tree.held, letGo)
			tree.mu.Unlock()
			select {
			case <-letGo:
			case <-stopped:
			}
		}
		cfg.testOnly.jobTreeDrainBeforeOutstanding = func(s *Session) {
			if s.jobManager.hasRunningDrainJob() {
				tree.beforeScan()
			}
		}
		cfg.testOnly.jobTreeDrainParked = func(s *Session) {
			if s.jobManager.hasRunningDrainJob() {
				tree.parked.Add(1)
			}
		}
	})
	t.Cleanup(func() {
		env.releaseJob()
		close(stopped)
	})
	return tree
}

// start runs the root's turn and waits until every delegate is blocked.
func (h *heldReleaseTree) start(t *testing.T) {
	t.Helper()
	if _, err := h.root.ProcessInput(t.Context(), "start", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	synctest.Wait()
}

// release lets go every finished delegate that waits, waits until everything is
// blocked again, and returns how many it let go.
func (h *heldReleaseTree) release() int {
	h.mu.Lock()
	held := h.held
	h.held = nil
	h.mu.Unlock()
	for _, letGo := range held {
		close(letGo)
	}
	synctest.Wait()
	return len(held)
}

func startShellResponse(llm.Request) llm.Response {
	args, _ := json.Marshal(map[string]any{"command": idleShellCommand, "mode": "background"})
	return agenttest.ToolCallResponse(llm.ToolCallData{ID: "shell", Name: "shell", Arguments: args, Type: "function"})
}

func reportResponse(llm.Request) llm.Response {
	return agenttest.CommunicateResponse(true, "report")
}

func startDelegate(marker string) func(llm.Request) llm.Response {
	return func(llm.Request) llm.Response { return delegateToolResponse(marker, marker+": work") }
}

// A drain waits for a delegate until the delegate's finished generation is
// released, which can come after the drain has handled the result. The release
// must wake it, whether it is the root's drain or a delegate's own.
func TestDelegateReleaseWakesParkedDrains(t *testing.T) {
	t.Parallel()
	for name, quietRow := range map[string]bool{"nothing owed": false, "a quiet row": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				tree := newHeldReleaseTree(t, "HOLDER", "WORKER")
				tree.quietRow = quietRow
				tree.adapter.script("root", startDelegate("HOLDER"), reportResponse)
				tree.adapter.script("HOLDER", startDelegate("WORKER"), reportResponse)
				tree.start(t)
				drained := make(chan error, 1)
				go func() {
					_, err := tree.root.DrainJobTree(t.Context())
					drained <- err
				}()
				synctest.Wait()
				released := 0
				for n := tree.release(); n != 0; n = tree.release() {
					released += n
				}
				select {
				case err := <-drained:
					if err != nil {
						t.Fatalf("DrainJobTree: %v", err)
					}
				default:
					t.Fatalf("the root's drain is still parked after %d releases, and no delegate is left to release", released)
				}
			})
		})
	}
}

// A model hears about its background job only once the job has outlasted a
// whole park of the drain. The release of a delegate the drain does not wait
// for must leave that park alone.
func TestDelegateReleaseLeavesUnrelatedDrainsParked(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tree := newHeldReleaseTree(t, "HOLDER", "SIBLING")
		tree.adapter.script("root", startDelegate("HOLDER"), startDelegate("SIBLING"), reportResponse)
		tree.adapter.script("HOLDER", startShellResponse, reportResponse)
		tree.start(t)
		calls, parked := len(tree.adapter.requestsFor("HOLDER")), tree.parked.Load()
		if parked != 1 {
			t.Fatalf("the holder's drain parked %d times before the release, want once", parked)
		}
		if n := tree.release(); n != 1 {
			t.Fatalf("%d delegates were released, want only the sibling", n)
		}
		if got := len(tree.adapter.requestsFor("HOLDER")); got != calls {
			t.Errorf("the sibling's release cost the holder %d model calls, want none", got-calls)
		}
		if got := tree.parked.Load(); got != parked {
			t.Errorf("the sibling's release woke the holder's drain %d times, want none", got-parked)
		}
	})
}

// A release can land inside a pass of the drain that waits for it, after the
// pass took its wake and before it looked at the tree. The pass then finds only
// the background job, and the pending wake ends the next park at once. The job
// has not outlasted a whole park, so the model must not hear about it.
func TestDelegateReleaseDoesNotCutTheBackgroundJobsPark(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tree := newHeldReleaseTree(t, "HOLDER", "WORKER")
		tree.adapter.script("root", startDelegate("HOLDER"), reportResponse)
		tree.adapter.script("HOLDER", startDelegate("WORKER"), startShellResponse, reportResponse)
		tree.start(t)
		calls := len(tree.adapter.requestsFor("HOLDER"))

		released := make(chan int, 1)
		tree.beforeScan = sync.OnceFunc(func() { released <- tree.release() })
		for _, holder := range tree.root.subagents.sessions() {
			holder.notify()
		}
		if n := <-released; n != 1 {
			t.Fatalf("%d delegates were released inside the pass, want only the worker", n)
		}
		synctest.Wait()
		if got := len(tree.adapter.requestsFor("HOLDER")); got != calls {
			t.Fatalf("the worker's release cost the holder %d model calls, want none", got-calls)
		}
	})
}
