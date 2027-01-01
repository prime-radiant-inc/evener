package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

func newRetirementDelegateController(t *testing.T) (*Session, *delegateTreeController, *RetirementController) {
	t.Helper()
	root := newQueuePersistTestSession(t, t.TempDir())
	// These fixtures exercise whole-tree retirement and idle entrypoints over
	// LIVE child runtimes; the per-delegate idle release is a separate subject
	// with its own test, so keep the children deliberately warm here.
	updateSessionTestConfig(root, func(cfg *testConfig) { cfg.disableDelegateIdleRelease = true })
	c, err := NewRetirementController(0, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	if root.delegateController == nil {
		t.Fatal("root delegate controller is nil")
	}
	return root, root.delegateController, c
}

type retirementDelegateAdapter struct{ fakeAdapter }

func (a *retirementDelegateAdapter) Complete(_ context.Context, req llm.Request) (llm.Response, error) {
	response := communicateWithDefaultOutput("result-sentinel")
	response.Provider, response.Model = a.name, req.Model
	return response, nil
}

func retirementIdleDelegate(t *testing.T, root *Session) delegateResult {
	t.Helper()
	root.client.Register(&retirementDelegateAdapter{name: "openai"})
	result := root.createDelegate(context.Background(), delegateArgs{Task: "idle-delegate-sentinel"})
	if result.Err != nil {
		t.Fatal(result.Err)
	}
	retirementSettleDelegate(t, root, result)
	return result
}

// retirementIdleDelegateWithTranscriptAttention appends one attention item to
// a live idle delegate's transcript without opening it, so the transcript owes
// the item while the controller holds no wake for it.
func retirementIdleDelegateWithTranscriptAttention(t *testing.T, root *Session, attentionID, content string) delegateResult {
	t.Helper()
	d := retirementIdleDelegate(t, root)
	sub := root.subagents.get(d.ChildSessionID)
	if _, err := sub.sess.appendDelegateNotificationDurably(attentionID, content); err != nil {
		t.Fatal(err)
	}
	return d
}

// retirementColdIdleDelegate creates a settled idle delegate, then reclaims
// its runtime through production capacity reclamation including actual child
// teardown, leaving a durable-only member.
func retirementColdIdleDelegate(t *testing.T, root *Session, tree *delegateTreeController) delegateResult {
	t.Helper()
	d := retirementIdleDelegate(t, root)
	if err := root.reclaimDelegateRuntimeCapacity(tree.maxRetainedTerminal); err != nil {
		t.Fatal(err)
	}
	return d
}

// retirementRunnerCompletionTripwire bounds retirementSettleDelegate's wait for
// a created delegate runner's first generation to finish: sub.done, closed at
// the end of the stable-run finalize tail (subagents.go). That is the same close
// point idleReleaseFirstGenerationTripwire documents, so the bound is shared
// rather than duplicated. The retirement fixture does not set ForceRealIO, so
// that comment's fsync detail does not apply here, but the span (model turn,
// settlement, announcement, attention re-arm) and the bound do. No fixture
// channel closes `done` and no production deadline precedes it: the launch adds
// only cancellation over the caller's context and the fixture passes
// context.Background().
const retirementRunnerCompletionTripwire = idleReleaseFirstGenerationTripwire

func retirementSettleDelegate(t *testing.T, root *Session, result delegateResult) {
	t.Helper()
	sub := root.subagents.get(result.ChildSessionID)
	if sub == nil {
		t.Fatal("created delegate missing from original manager")
	}
	sub.mu.Lock()
	done := sub.done
	sub.mu.Unlock()
	select {
	case <-done:
	case <-time.After(retirementRunnerCompletionTripwire):
		t.Fatal("delegate runner did not finish")
	}
	if _, err := root.ProcessInput(context.Background(), "settle-root-sentinel", nil); err != nil {
		t.Fatal(err)
	}
	// The child's task and the settle turn each launched their session's async
	// namer, which holds an "autonomous" retirement lease until it finishes and
	// is joined by neither the run's done channel nor ProcessInput.
	joinRetirementTreeEmitters(root)
}

// retirementModelBarrier parks exactly one provider call: the named session's
// own turn model call. sessionID is that session's id, which every turn request
// carries (Session.applyModelRequestMetadata) while the client's auxiliary calls
// do not: initial-prompt session naming goes through llm.GenerateObject and
// leaves SessionID empty, and a turn on any other session carries a different id.
// Gating on the id — rather than on "the first call to arrive" — is what makes
// entered mean the delegate's turn is parked; without it the async naming call
// is often the first caller, the real turn has not dispatched, and the stop
// cancels the run before it ever reaches the model, which mutates the delegate
// store mid-assertion.
type retirementModelBarrier struct {
	retirementDelegateAdapter
	sessionID string
	once      sync.Once
	entered   chan struct{}
	resume    chan struct{}
}

func (a *retirementModelBarrier) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	if req.SessionID != a.sessionID {
		return a.retirementDelegateAdapter.Complete(ctx, req)
	}
	a.once.Do(func() { close(a.entered); <-a.resume })
	return a.retirementDelegateAdapter.Complete(ctx, req)
}

// retirementStartBlockedDelegateSend registers a model barrier for the
// delegate's next turn and sends sentinel into it, leaving the turn parked
// until the returned release runs.
func retirementStartBlockedDelegateSend(t *testing.T, root *Session, d delegateResult, sentinel string) (*retirementModelBarrier, func()) {
	t.Helper()
	adapter := &retirementModelBarrier{name: "openai", sessionID: d.ChildSessionID, entered: make(chan struct{}), resume: make(chan struct{})}
	release := sync.OnceFunc(func() { close(adapter.resume) })
	root.client.Register(adapter)
	if result := (delegateRuntime{owner: root}).send(context.Background(), d.DelegateID, sentinel, 0).result; result.Err != nil {
		release()
		t.Fatal(result.Err)
	}
	return adapter, release
}

func retirementAwait(t *testing.T, ready <-chan struct{}) {
	t.Helper()
	testwait.Receive(t, "the external dependency barrier", ready)
}

// retirementColdClaimTripwire bounds each blocking wait in
// retirementPauseColdClaim. The reach wait it bounds is NOT the rendezvous the
// old inline comment claimed: it spans the claim's whole path to the target
// member's metadata read — the controller lock, setRetirementFence and the tree
// owner scan, the transcript folds and cold evidence of every member ordered
// before the target, and the read itself — and the claim can instead return
// before it ever reads. That early return is a state this barrier must name, not
// time out: TryClaim refuses early while a lease is held or the controller is
// not resident, setRetirementFence refuses on a leftover
// fence, and retirementEvidence returns early when a cold member's evidence read
// errors. At rest the read is reached in well
// under a millisecond, so this is a hang guard, never a speed assertion, and 30s
// matches this package's standing whole-operation tripwire for in-process work
// (stallHandshakeTimeout, retirementCreateBarrierTripwire, stalledRefreshTripwire,
// idleReleaseFirstGenerationTripwire).
const retirementColdClaimTripwire = 30 * time.Second

// A FIFO pauses the real cold metadata read after outer admission has closed.
// No controller phase, scheduler or claim is forged by this barrier.
func retirementPauseColdClaim(t *testing.T, c *RetirementController, path string) func() {
	t.Helper()
	if _, err := exec.LookPath("mkfifo"); err != nil {
		t.Skip("cold filesystem barrier requires mkfifo")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, path+".original"); err != nil {
		t.Fatal(err)
	}
	var restoreOnce sync.Once
	restore := func() {
		restoreOnce.Do(func() {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				t.Error(err)
			}
			if err := os.Rename(path+".original", path); err != nil {
				t.Error(err)
			}
		})
	}
	if output, err := exec.Command("mkfifo", path).CombinedOutput(); err != nil {
		restore()
		t.Fatalf("mkfifo: %s %v", output, err)
	}
	type result struct {
		claim *RetirementClaim
		state RetirementSnapshot
		err   error
	}
	done := make(chan result, 1)
	go func() { claim, state, err := c.TryClaim(true); done <- result{claim, state, err} }()
	type opened struct {
		f   *os.File
		err error
	}
	writer := make(chan opened, 1)
	go func() { f, err := os.OpenFile(path, os.O_WRONLY, 0600); writer <- opened{f, err} }()
	// abandon releases the writer goroutine (so a failing wait leaks neither it
	// nor the FIFO) and puts the real metadata file back.
	abandon := func() {
		guard, err := os.OpenFile(path, os.O_RDWR, 0600)
		if err != nil {
			// The FIFO is still linked here, so this is not a missing-file race:
			// report it rather than leaving the writer goroutine parked.
			t.Error(err)
			restore()
			return
		}
		select {
		case w := <-writer:
			if w.f != nil {
				w.f.Close()
			}
		case <-time.After(retirementColdClaimTripwire):
			t.Error("cold claim writer never paired with the guard reader")
		}
		if err := guard.Close(); err != nil {
			t.Error(err)
		}
		restore()
	}
	var out opened
	// Each arm names its state: the FIFO pairing means the claim reached the
	// metadata read; the claim's own return means it never will; the tripwire
	// means it has done neither.
	select {
	case out = <-writer:
	case returned := <-done:
		abandon()
		if returned.claim != nil {
			// The claim can only reach the read by opening the FIFO, so an
			// admitted claim here means the read was skipped; abort it rather
			// than leave the controller preparing.
			c.Abort(returned.claim, "")
		}
		t.Fatalf("cold claim returned before reaching its metadata read (claim=%v err=%v phase=%q blockers=%+v): the fixture's FIFO never paired, so the claim did not read the cold member's metadata", returned.claim != nil, returned.err, returned.state.Phase, returned.state.Blockers)
	case <-time.After(retirementColdClaimTripwire):
		abandon()
		t.Fatalf("cold claim did not reach metadata read within %s and has not returned: it is still inside its pre-read path", retirementColdClaimTripwire)
	}
	if out.err != nil {
		restore()
		t.Fatal(out.err)
	}
	finished := false
	finish := func() {
		if finished {
			return
		}
		finished = true
		// Every path that reaches this cleanup has a paired writer: the failing
		// wait arms above Fatal before t.Cleanup(finish) is registered, and the
		// callers only reach finish after the writer arm. The guard is defensive.
		if out.f == nil {
			return
		}
		if _, err := out.f.Write(data); err != nil {
			t.Error(err)
		}
		if err := out.f.Close(); err != nil {
			t.Error(err)
		}
		select {
		case got := <-done:
			if got.claim != nil {
				c.Abort(got.claim, "")
				t.Error("populated source admitted retirement")
			}
			if got.err != nil && !errors.Is(got.err, errDelegateTargetBusy) {
				t.Error(got.err)
			}
		case <-time.After(retirementColdClaimTripwire):
			t.Error("cold claim did not finish")
		}
		restore()
	}
	t.Cleanup(finish)
	return finish
}

func retirementDelegateDurableState(t *testing.T, tree *delegateTreeController) []byte {
	t.Helper()
	tree.mu.Lock()
	state, err := json.Marshal(tree.durable)
	tree.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	return state
}
