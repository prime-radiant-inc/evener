package agent

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/naming"
	tooldefs "primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

type retirementAttentionAdapter struct {
	retirementDelegateAdapter
	fail    atomic.Bool
	settled atomic.Int32
}

func (a *retirementAttentionAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	a.mu.Lock()
	a.requests = append(a.requests, req)
	a.mu.Unlock()
	if a.fail.Load() {
		return llm.Response{}, context.Canceled
	}
	a.settled.Add(1)
	return a.retirementDelegateAdapter.Complete(ctx, req)
}

// A real delegate result creates root attention. A failed provider turn arms
// the actual retry, whose wake can outlive successful receipt consumption.
func TestRetirementAutonomousAttentionRetryWake(t *testing.T) {
	t.Parallel()
	for _, attachBefore := range []bool{true, false} {
		t.Run(fmt.Sprintf("attached-first=%t", attachBefore), func(t *testing.T) {
			retirementAttentionRetryWake(t, attachBefore)
		})
	}
}

func retirementAttentionRetryWake(t *testing.T, attachBefore bool) {
	t.Helper()
	clk := agenttest.NewFakeClock()
	adapter := &retirementAttentionAdapter{name: "openai"}
	root := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), clock: clk, MaxSubagentDepth: 1}), withAdapter(adapter))
	var c *RetirementController
	if attachBefore {
		c = retirementEvidenceController(t, root)
	}
	d := root.createDelegate(context.Background(), delegateArgs{Task: "original attention retry source"})
	if d.Err != nil {
		t.Fatal(d.Err)
	}
	sub := root.subagents.get(d.ChildSessionID)
	sub.mu.Lock()
	done := sub.done
	sub.mu.Unlock()
	retirementAwait(t, done)
	// done does not cover the namer the child's first turn launched.
	joinRetirementTreeEmitters(sub.sess)
	path := transcriptPath(root.stateDir, root.id)
	original, err := attentionfold.Read(path, root.id)
	if err != nil || len(original.PendingIDs()) != 1 {
		t.Fatalf("actual delegate result did not create original attention: %+v %v", original.PendingIDs(), err)
	}
	id := original.PendingIDs()[0]
	adapter.fail.Store(true)
	if _, err := root.ProcessInputKind(context.Background(), "", nil, EntryNotification); !errors.Is(err, context.Canceled) {
		t.Fatalf("provider failure = %v", err)
	}
	adapter.fail.Store(false)
	root.attentionMu.Lock()
	active := root.rootAttentionRetry.Active()
	root.attentionMu.Unlock()
	if !active {
		t.Fatal("failed original attention turn did not arm retry")
	}
	entered, resume := make(chan struct{}), make(chan struct{})
	var armed atomic.Bool
	root.SetNotifyFunc(func() {
		if armed.CompareAndSwap(true, false) {
			close(entered)
			<-resume
		}
	})
	defer func() { close(resume); clk.Drain(); root.SetNotifyFunc(nil) }()
	armed.Store(true)
	clk.Advance(backoff.InitialDelay)
	retirementAwait(t, entered)
	if c == nil {
		c = retirementEvidenceController(t, root)
	}
	pendingClaim, pendingState, pendingErr := c.TryClaim(true)
	if pendingClaim != nil {
		if err := c.Abort(pendingClaim, ""); err != nil {
			t.Fatal(err)
		}
	}
	if pendingErr != nil || pendingClaim != nil {
		t.Fatalf("original pending attention escaped: %+v %v", pendingState, pendingErr)
	}
	preserved, err := attentionfold.Read(path, root.id)
	if err != nil || !reflect.DeepEqual(preserved, original) {
		t.Fatalf("refused claim changed original pending source: %v", err)
	}
	beforeCalls := adapter.settled.Load()
	beforeRequests := len(adapter.Requests())
	if _, err := root.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatal(err)
	}
	settled, err := attentionfold.Read(path, root.id)
	if err != nil || !reflect.DeepEqual(settled.Content[id], original.Content[id]) || settled.Resolutions[id] != attentionfold.Consumed || len(settled.PendingIDs()) != 0 || adapter.settled.Load() <= beforeCalls || !requestsContain(adapter.Requests()[beforeRequests:], original.Content[id].Text()) {
		t.Fatalf("original source did not reach provider and settle: %v %+v", err, settled.Resolutions)
	}
	claim, state, claimErr := c.TryClaim(true)
	if claim != nil {
		if err := c.Abort(claim, ""); err != nil {
			t.Fatal(err)
		}
	}
	if claimErr != nil || claim != nil {
		t.Fatalf("unsettled original attention wake escaped: %+v %v", state, claimErr)
	}
	resume <- struct{}{}
	clk.Drain()
	assertRetirementEvidenceEligible(t, c)
}

func TestRetirementAutonomousAttentionRetryOverlap(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	adapter := &retirementAttentionAdapter{name: "openai"}
	root := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), clock: clk, MaxSubagentDepth: 1}), withAdapter(adapter))
	entered := []chan struct{}{make(chan struct{}), make(chan struct{})}
	resume := []chan struct{}{make(chan struct{}), make(chan struct{})}
	defer func() {
		for _, ch := range resume {
			select {
			case <-ch:
			default:
				close(ch)
			}
		}
		clk.Drain()
	}()
	// Pause each root attention retry callback in place. The seam fires inside
	// scheduleRootAttentionRetryLocked's callback, right after it takes ownership
	// (beginAttentionCallback succeeded, so the outstanding callback already
	// projects a notification blocker), so the pause belongs to that callback by
	// construction. It replaces a notify hook gated on root.attentionCallbacks,
	// which identified a counter value rather than the caller: a foreign wake
	// landing between the retry's increment and its own notify matched the same
	// count and could still steal the pause, letting the retry run unpaused and
	// the later blocker check find no notification evidence (#1879's "missing
	// notification evidence").
	var gate atomic.Int32
	root.cfg.testOnly.rootAttentionRetryCallback = func() {
		if selected := gate.Swap(0); selected != 0 {
			close(entered[selected-1])
			<-resume[selected-1]
		}
	}
	var c *RetirementController
	for i := range 2 {
		d := root.createDelegate(context.Background(), delegateArgs{Task: "original overlapping attention"})
		if d.Err != nil {
			t.Fatal(d.Err)
		}
		sub := root.subagents.get(d.ChildSessionID)
		sub.mu.Lock()
		done := sub.done
		sub.mu.Unlock()
		retirementAwait(t, done)
		// done does not cover the namer the child's first turn launched.
		joinRetirementTreeEmitters(sub.sess)
		path := transcriptPath(root.stateDir, root.id)
		original, err := attentionfold.Read(path, root.id)
		if err != nil || len(original.PendingIDs()) != 1 {
			t.Fatalf("original overlapping source missing: %v %v", original.PendingIDs(), err)
		}
		id := original.PendingIDs()[0]
		adapter.fail.Store(true)
		if _, err := root.ProcessInputKind(context.Background(), "", nil, EntryNotification); !errors.Is(err, context.Canceled) {
			t.Fatalf("provider failure = %v", err)
		}
		adapter.fail.Store(false)
		gate.Store(int32(i + 1))
		clk.Advance(backoff.InitialDelay)
		retirementAwait(t, entered[i])
		if c == nil {
			c = retirementEvidenceController(t, root)
		}
		assertRetirementEvidenceBlocked(t, c, "notification")
		preserved, err := attentionfold.Read(path, root.id)
		if err != nil || !reflect.DeepEqual(preserved, original) {
			t.Fatalf("refusal changed original overlapping source: %v", err)
		}
		beforeRequests := len(adapter.Requests())
		if _, err := root.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
			t.Fatal(err)
		}
		settled, err := attentionfold.Read(path, root.id)
		if err != nil || !reflect.DeepEqual(settled.Content[id], original.Content[id]) || settled.Resolutions[id] != attentionfold.Consumed || !requestsContain(adapter.Requests()[beforeRequests:], original.Content[id].Text()) {
			t.Fatalf("original overlapping source did not reach provider and settle: %v", err)
		}
	}
	close(resume[1])
	testwait.Until(t, "later attention callback settlement", func() bool {
		root.attentionMu.Lock()
		defer root.attentionMu.Unlock()
		return root.attentionCallbacks == 1
	})
	assertRetirementEvidenceBlocked(t, c, "notification")
	close(resume[0])
	clk.Drain()
	root.attentionMu.Lock()
	remaining := root.attentionCallbacks
	root.attentionMu.Unlock()
	if remaining != 0 {
		t.Fatalf("settled callbacks retained %d registrations", remaining)
	}
	assertRetirementEvidenceEligible(t, c)
}

// A superseded root attention retry callback must not take the pause seam: its
// generation no longer matches, so it returns at scheduleRootAttentionRetryLocked's
// early return instead of proceeding. If the seam fired before that check, a
// doomed timer would consume the gate a live retry needs, reintroducing the
// mis-attribution #1879's flake was.
func TestRetirementRootAttentionRetrySeamSkipsStaleCallback(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	root := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), clock: clk}))
	defer root.Close()
	var fired atomic.Int32
	root.cfg.testOnly.rootAttentionRetryCallback = func() { fired.Add(1) }

	root.attentionMu.Lock()
	root.rootAttentionWakeIDs["stale-seam-source"] = struct{}{}
	root.scheduleRootAttentionRetryLocked()
	// Supersede the armed callback (a newer schedule or a reset invalidated it)
	// before it fires; the parked timer is not cancelled, so it still runs.
	root.resetRootAttentionRetryLocked()
	root.attentionMu.Unlock()

	clk.Advance(backoff.InitialDelay)
	clk.Drain()
	if got := fired.Load(); got != 0 {
		t.Fatalf("stale retry callback fired the pause seam %d times, want 0", got)
	}
}

// A root attention retry callback that fires while the rail is parked must not
// take the pause seam either: it returns at the parkedAtFire early return
// instead of proceeding. Parking is the durable hold a Stop takes, so this is
// the second early return the seam must sit behind, beside the stale-generation
// case above.
func TestRetirementRootAttentionRetrySeamSkipsParkedCallback(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	root := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), clock: clk}))
	defer root.Close()
	var fired atomic.Int32
	root.cfg.testOnly.rootAttentionRetryCallback = func() { fired.Add(1) }

	root.attentionMu.Lock()
	root.rootAttentionWakeIDs["parked-seam-source"] = struct{}{}
	root.scheduleRootAttentionRetryLocked()
	root.attentionMu.Unlock()

	// Park the rail before the armed callback fires; the parked timer is not
	// cancelled, so it still runs and reads the hold.
	if err := root.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.QueueHeld = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !root.rootAttentionRailParked() {
		t.Fatal("fixture: the attention rail is not parked")
	}

	clk.Advance(backoff.InitialDelay)
	clk.Drain()
	if got := fired.Load(); got != 0 {
		t.Fatalf("parked retry callback fired the pause seam %d times, want 0", got)
	}
}

func TestRetirementAutonomousAttentionRetryStale(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	adapter := &retirementAttentionAdapter{name: "openai"}
	root := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), clock: clk, MaxSubagentDepth: 1}), withAdapter(adapter))
	c := retirementEvidenceController(t, root)
	var wakes atomic.Int32
	root.SetNotifyFunc(func() { wakes.Add(1) })
	for _, stale := range []bool{true, false} {
		d := root.createDelegate(context.Background(), delegateArgs{Task: "original stale/rearmed attention"})
		if d.Err != nil {
			t.Fatal(d.Err)
		}
		sub := root.subagents.get(d.ChildSessionID)
		sub.mu.Lock()
		done := sub.done
		sub.mu.Unlock()
		retirementAwait(t, done)
		// done does not cover the namer the child's first turn launched.
		joinRetirementTreeEmitters(sub.sess)
		path := transcriptPath(root.stateDir, root.id)
		original, err := attentionfold.Read(path, root.id)
		if err != nil || len(original.PendingIDs()) != 1 {
			t.Fatalf("original source not pending: %v %v", original.PendingIDs(), err)
		}
		id := original.PendingIDs()[0]
		adapter.fail.Store(true)
		if _, err := root.ProcessInputKind(context.Background(), "", nil, EntryNotification); !errors.Is(err, context.Canceled) {
			t.Fatalf("provider failure = %v", err)
		}
		adapter.fail.Store(false)
		root.attentionMu.Lock()
		active := root.rootAttentionRetry.Active()
		root.attentionMu.Unlock()
		if !active {
			t.Fatal("real failure did not schedule retry")
		}
		if !stale {
			beforeWake := wakes.Load()
			clk.Advance(backoff.InitialDelay)
			clk.Drain()
			if wakes.Load() != beforeWake+1 {
				t.Fatalf("retry after Abort did not wake: %d -> %d", beforeWake, wakes.Load())
			}
		}
		beforeRequests := len(adapter.Requests())
		if _, err := root.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
			t.Fatal(err)
		}
		beforeClaim, err := attentionfold.Read(path, root.id)
		if err != nil || !reflect.DeepEqual(beforeClaim.Content[id], original.Content[id]) || beforeClaim.Resolutions[id] != attentionfold.Consumed || !requestsContain(adapter.Requests()[beforeRequests:], original.Content[id].Text()) {
			t.Fatalf("original source not delivered/consumed: %v", err)
		}
		claim, state, err := c.TryClaim(true)
		if err != nil || claim == nil {
			t.Fatalf("settled source remained blocked: %+v %v", state, err)
		}
		beforeWake := wakes.Load()
		clk.Advance(backoff.InitialDelay)
		clk.Drain()
		afterClaim, readErr := attentionfold.Read(path, root.id)
		root.attentionMu.Lock()
		active = root.rootAttentionRetry.Active()
		root.attentionMu.Unlock()
		if err := c.Abort(claim, ""); err != nil {
			t.Fatal(err)
		}
		if readErr != nil || !reflect.DeepEqual(afterClaim, beforeClaim) || active || wakes.Load() != beforeWake {
			t.Fatalf("stale callback changed original source or stranded retry: %v active=%t wakes=%d/%d", readErr, active, beforeWake, wakes.Load())
		}
	}
	assertRetirementEvidenceEligible(t, c)
}

// A one-shot root-attention retry callback fired inside a real TryClaim
// preparing window is refused admission. Before the repair it returned with
// rootAttentionRetry.active still set and no live timer, stranding the retained
// source; this case requires the refusal to clear the armed flag and
// synchronously re-arm so the next firing wakes delivery of the original
// source.
func TestRetirementAutonomousAttentionRetryRefusedRearms(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	adapter := &retirementAttentionAdapter{name: "openai"}
	root := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), clock: clk, MaxSubagentDepth: 1}), withAdapter(adapter))
	c := retirementEvidenceController(t, root)
	var wakes atomic.Int32
	root.SetNotifyFunc(func() { wakes.Add(1) })
	d := root.createDelegate(context.Background(), delegateArgs{Task: "refused attention retry source"})
	if d.Err != nil {
		t.Fatal(d.Err)
	}
	sub := root.subagents.get(d.ChildSessionID)
	sub.mu.Lock()
	done := sub.done
	sub.mu.Unlock()
	retirementAwait(t, done)
	// done does not cover the namer the child's first turn launched.
	joinRetirementTreeEmitters(sub.sess)
	path := transcriptPath(root.stateDir, root.id)
	original, err := attentionfold.Read(path, root.id)
	if err != nil || len(original.PendingIDs()) != 1 {
		t.Fatalf("actual delegate result did not create original attention: %+v %v", original.PendingIDs(), err)
	}
	id := original.PendingIDs()[0]
	adapter.fail.Store(true)
	if _, err := root.ProcessInputKind(context.Background(), "", nil, EntryNotification); !errors.Is(err, context.Canceled) {
		t.Fatalf("provider failure = %v", err)
	}
	adapter.fail.Store(false)
	root.attentionMu.Lock()
	active := root.rootAttentionRetry.Active()
	root.attentionMu.Unlock()
	if !active {
		t.Fatal("failed original attention turn did not arm retry")
	}
	clk.BlockUntil(1)

	// Park the real evidence pass inside its preparing window on the job
	// manager's own lock; the root attention source keeps the grant refused.
	root.jobManager.mu.Lock()
	// A tripwire failure below must not leave the lock held: the session's
	// cleanup takes it, and would hang the package instead of failing the test.
	unlockJobs := sync.OnceFunc(root.jobManager.mu.Unlock)
	defer unlockJobs()
	type claimResult struct {
		claim *RetirementClaim
		state RetirementSnapshot
		err   error
	}
	resultCh := make(chan claimResult, 1)
	go func() {
		claim, state, err := c.TryClaim(true)
		resultCh <- claimResult{claim, state, err}
	}()
	// The evidence pass is parked on the owner lock held above, so the real
	// preparing phase is a stable state to wait for.
	testwait.Until(t, "real TryClaim preparing window", func() bool {
		return c.Snapshot().Phase == "preparing"
	})
	clk.Advance(backoff.InitialDelay)
	clk.Drain()
	unlockJobs()
	res := <-resultCh
	if res.err != nil || res.claim != nil {
		t.Fatalf("pending attention source escaped preparing: %+v %v", res.state, res.err)
	}
	preserved, err := attentionfold.Read(path, root.id)
	if err != nil || !reflect.DeepEqual(preserved, original) {
		t.Fatalf("refused claim changed original pending source: %v", err)
	}

	beforeWake := wakes.Load()
	clk.Advance(backoff.InitialDelay)
	clk.Drain()
	if wakes.Load() != beforeWake+1 {
		t.Fatalf("re-armed attention retry did not fire: before=%d after=%d", beforeWake, wakes.Load())
	}
	beforeRequests := len(adapter.Requests())
	if _, err := root.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatal(err)
	}
	settled, err := attentionfold.Read(path, root.id)
	if err != nil || !reflect.DeepEqual(settled.Content[id], original.Content[id]) || settled.Resolutions[id] != attentionfold.Consumed || len(settled.PendingIDs()) != 0 || !requestsContain(adapter.Requests()[beforeRequests:], original.Content[id].Text()) {
		t.Fatalf("original source did not reach provider and settle: %v %+v", err, settled.Resolutions)
	}
	assertRetirementEvidenceEligible(t, c)
}

// A delegate attention arm that failed and owes a retry is session-level
// pending work: sessionWorkPending already includes
// hasPendingDelegateAttentionArmRetry, so retirement evidence must read the
// same owner state and keep the session blocked until the retry callback
// settles the exact arm it retained.
func TestRetirementAttentionArmRetryPending(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	root := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), clock: clk, MaxSubagentDepth: 1}))
	defer root.Close()
	c := retirementEvidenceController(t, root)
	retirementIdleDelegate(t, root)
	assertRetirementEvidenceEligible(t, c)
	injected := errors.New("injected attention arm fold failure")
	root.cfg.testOnly.delegateAttentionReadFold = func(string, string) (attentionfold.Fold, error) {
		return attentionfold.Fold{}, injected
	}
	if err := root.armDelegateAttention("original-arm-retry-attention"); !errors.Is(err, injected) {
		t.Fatalf("arm = %v, want %v", err, injected)
	}
	root.attentionMu.Lock()
	_, held := root.delegateAttentionArmIDs["original-arm-retry-attention"]
	retryActive := root.delegateAttentionArmRetry.Active()
	root.attentionMu.Unlock()
	if !held || !retryActive {
		t.Fatalf("failed arm not retained for retry: held=%t active=%t", held, retryActive)
	}
	claim, state, err := c.TryClaim(true)
	if claim != nil {
		if abortErr := c.Abort(claim, ""); abortErr != nil {
			t.Fatal(abortErr)
		}
	}
	if claim != nil || err != nil {
		t.Fatalf("pending attention arm retry escaped: %+v %v", state, err)
	}
	if !slices.ContainsFunc(state.Blockers, func(b RetirementBlocker) bool {
		return b.Category == "notification" && b.SessionID == root.id
	}) {
		t.Fatalf("arm retry evidence lost its original owner: %+v", state)
	}
	// Real settlement: the armed retry callback re-arms and clears the exact ID.
	root.cfg.testOnly.delegateAttentionReadFold = nil
	clk.Advance(backoff.InitialDelay)
	clk.Drain()
	root.attentionMu.Lock()
	remaining := len(root.delegateAttentionArmIDs)
	stillActive := root.delegateAttentionArmRetry.Active()
	root.attentionMu.Unlock()
	if remaining != 0 || stillActive {
		t.Fatalf("settled arm retry still pending: ids=%d active=%t", remaining, stillActive)
	}
	assertRetirementEvidenceEligible(t, c)
}

// A refused arm that lands while the paced retry is already armed leaves that
// retry on its original schedule. Re-arming on every refusal would push the
// retry back each time, so a steady stream of refusals would starve it.
func TestDelegateAttentionArmRefusalDoesNotPostponeArmedRetry(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	root := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), clock: clk, MaxSubagentDepth: 1}))
	defer root.Close()
	injected := errors.New("injected attention arm fold failure")
	root.cfg.testOnly.delegateAttentionReadFold = func(string, string) (attentionfold.Fold, error) {
		return attentionfold.Fold{}, injected
	}
	if err := root.armDelegateAttention("first-refused-arm"); !errors.Is(err, injected) {
		t.Fatalf("first arm = %v, want %v", err, injected)
	}
	clk.Advance(backoff.InitialDelay / 2)
	if err := root.armDelegateAttention("second-refused-arm"); !errors.Is(err, injected) {
		t.Fatalf("second arm = %v, want %v", err, injected)
	}
	root.cfg.testOnly.delegateAttentionReadFold = nil
	clk.Advance(backoff.InitialDelay / 2)
	clk.Drain()
	root.attentionMu.Lock()
	remaining := len(root.delegateAttentionArmIDs)
	root.attentionMu.Unlock()
	if remaining != 0 {
		t.Fatalf("%d refused arms still await a retry after the original schedule elapsed", remaining)
	}
}

// The arm fault stands in for an arm the controller refused, so a faulted arm
// must flow through the refusal's own bookkeeping: the id is retained and the
// paced retry scheduled, and the retry re-arms through
// armDelegateAttentionOnce, past the still-installed fault — the documented
// mirror of a refused arm whose paced retry later succeeds. Before the repair
// the seam returned ahead of the bookkeeping, so a test relying on the
// documented retry waited on a timer nobody started.
func TestDelegateAttentionArmFaultRetainsRefusedArmForPacedRetry(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	adapter := &retirementAttentionAdapter{name: "openai"}
	root := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), clock: clk, MaxSubagentDepth: 1}), withAdapter(adapter))
	d := root.createDelegate(context.Background(), delegateArgs{Task: "arm fault retry source"})
	if d.Err != nil {
		t.Fatal(d.Err)
	}
	sub := root.subagents.get(d.ChildSessionID)
	sub.mu.Lock()
	done := sub.done
	sub.mu.Unlock()
	retirementAwait(t, done)
	// done does not cover the namer the child's first turn launched.
	joinRetirementTreeEmitters(sub.sess)
	path := transcriptPath(root.stateDir, root.id)
	original, err := attentionfold.Read(path, root.id)
	if err != nil || len(original.PendingIDs()) != 1 {
		t.Fatalf("actual delegate result did not create original attention: %+v %v", original.PendingIDs(), err)
	}
	id := original.PendingIDs()[0]
	injected := errors.New("test: arm refused by fault")
	updateSessionTestConfig(root, func(cfg *testConfig) {
		cfg.delegateAttentionArmFault = func() error { return injected }
	})
	if armErr := root.armDelegateAttention(id); !errors.Is(armErr, injected) {
		t.Fatalf("arm = %v, want %v", armErr, injected)
	}
	root.attentionMu.Lock()
	_, held := root.delegateAttentionArmIDs[id]
	retryActive := root.delegateAttentionArmRetry.Active()
	root.attentionMu.Unlock()
	if !held || !retryActive {
		t.Fatalf("faulted arm not retained for its paced retry: held=%t active=%t", held, retryActive)
	}
	// The premise the retry's settlement is read against: nothing presents
	// the row in between, so the pending resolution is the retry's own work.
	stillPending, readErr := attentionfold.Read(path, root.id)
	if readErr != nil || len(stillPending.PendingIDs()) != 1 || stillPending.PendingIDs()[0] != id {
		t.Fatalf("faulted arm changed the pending row: %+v %v", stillPending.PendingIDs(), readErr)
	}
	// The paced retry re-arms past the still-installed fault, through
	// armDelegateAttentionOnce — the only nil-returning route while the
	// fault stands — so the retained id settles and the timer stands down.
	clk.Advance(backoff.InitialDelay)
	clk.Drain()
	root.attentionMu.Lock()
	remaining := len(root.delegateAttentionArmIDs)
	stillActive := root.delegateAttentionArmRetry.Active()
	root.attentionMu.Unlock()
	if remaining != 0 || stillActive {
		t.Fatalf("paced retry did not re-arm past the fault: ids=%d active=%t", remaining, stillActive)
	}
}

// Root attention paused by a permanent provider failure with no fresh wake
// waits on the user, so it must not pin the session from retirement. A fresh
// delegate wake puts it back on the autonomous list.
func TestRetirementPausedRootAttentionIsNotABlocker(t *testing.T) {
	t.Parallel()
	root := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MaxSubagentDepth: 1}))
	defer root.Close()
	c := retirementEvidenceController(t, root)
	retirementIdleDelegate(t, root)
	assertRetirementEvidenceEligible(t, c)

	root.attentionMu.Lock()
	root.rootAttentionWakeIDs["paused-root-attention"] = struct{}{}
	root.rootAttentionPaused = true
	root.rootAttentionWake = false
	root.attentionMu.Unlock()
	assertRetirementEvidenceEligible(t, c)

	root.attentionMu.Lock()
	root.rootAttentionWake = true
	root.attentionMu.Unlock()
	assertRetirementEvidenceBlocked(t, c, "notification")
}

// TestRetirementParkedRootAttentionDoesNotBlock pins that root delegate
// attention parked behind a Stop does not hold the daemon resident. Nothing in
// the process can deliver it: the rail waits for the user's re-engagement, and
// both the attention (transcript fold) and the park (the durable queue hold)
// survive retirement. So the daemon retires, the restored session comes back
// parked with the same attention pending and no wake, and the user's next
// message unparks it and arms the delivery.
func TestRetirementParkedRootAttentionDoesNotBlock(t *testing.T) {
	root, _, notifies, _ := newAttentionLivelockSession(t, nil)
	// An accepted Stop of a running turn writes the durable queue hold and
	// parks the rail; with no queued message left behind, this is the whole
	// state it leaves.
	if err := root.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.QueueHeld = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	root.parkRootDelegateAttention()
	armOneRootAttention(t, root, "dlg_parked", "delegate:dlg_parked/delivery/1")
	if wake, _, pending := attentionRailState(root); wake || pending != 1 || !root.rootAttentionRailParked() {
		t.Fatalf("fixture: wake=%t pending=%d parked=%t, want parked attention (false, 1, true)", wake, pending, root.rootAttentionRailParked())
	}
	baseline := notifies.Load()

	c := retirementEvidenceController(t, root)
	claim, state, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("parked attention held the daemon resident: %+v %v", state, err)
	}
	prepared, err := c.Prepare(context.Background(), claim)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if err := c.Commit(claim); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := c.DrainReaders(context.Background()); err != nil {
		t.Fatalf("DrainReaders: %v", err)
	}
	if err := root.ReleaseForRetirement(context.Background(), prepared); err != nil {
		t.Fatalf("ReleaseForRetirement: %v", err)
	}
	if got := notifies.Load(); got != baseline {
		t.Fatalf("retirement woke the stopped session %d time(s)", got-baseline)
	}

	meta, err := schema.LoadSessionMeta(root.stateDir, root.id)
	if err != nil {
		t.Fatalf("load meta: %v", err)
	}
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	restored, err := RestoreSessionFromMetaWithConfig(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{StateDir: root.stateDir})
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	t.Cleanup(func() { restored.Close() })
	if wake, _, pending := attentionRailState(restored); wake || pending != 1 || !restored.rootAttentionRailParked() {
		t.Fatalf("restored: wake=%t pending=%d parked=%t, want the attention still parked (false, 1, true)", wake, pending, restored.rootAttentionRailParked())
	}

	// The user's next message is the re-engagement that releases the park,
	// and the deferred attention arms its delivery.
	if _, err := restored.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "start-after-retirement",
		Input:            []appwire.InputItem{{Type: "text", Text: "the user comes back"}},
	}); err != nil {
		t.Fatalf("turn/start after retirement: %v", err)
	}
	if wake, _, pending := attentionRailState(restored); !wake || pending != 1 {
		t.Fatalf("after re-engagement: wake=%t pending=%d, want the parked attention armed (true, 1)", wake, pending)
	}
}

// The maintenance timer must fence launch before the first Git operation and
// retain ownership through its real control-environment cleanup. The runner
// barrier delegates to the actual Git implementation; no owner state is forged.
func TestRetirementAutonomousSweep(t *testing.T) {
	for _, order := range []string{"claim-first", "callback-first"} {
		t.Run(order, func(t *testing.T) {
			cfg := worktreeTestSessionConfig()
			cfg.clock = agenttest.NewFakeClock()
			r := newWorktreeRepoWithConfig(t, cfg)
			root := r.s
			c := retirementEvidenceController(t, root)
			assertRetirementEvidenceEligible(t, c)
			before, err := worktree.NewGitRunner(t.Context(), root.currentEnv())("worktree", "list", "--porcelain")
			if err != nil {
				t.Fatal(err)
			}
			entered, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			root.cfg.testOnly.worktreeGitRunner = func(ctx context.Context, env execenv.ExecutionEnvironment) worktree.GitRunner {
				next := worktree.NewGitRunner(ctx, env)
				return func(args ...string) (string, error) {
					if calls.Add(1) == 1 && order == "callback-first" {
						close(entered)
						<-resume
					}
					return next(args...)
				}
			}
			if order == "claim-first" {
				claim, state, err := c.TryClaim(true)
				if err != nil || claim == nil {
					t.Fatalf("claim: %+v, %v", state, err)
				}
				root.fireOpenLaneResidueSweep()
				if err := c.Abort(claim, ""); err != nil {
					t.Fatal(err)
				}
				if calls.Load() != 0 {
					t.Fatalf("refused maintenance performed %d Git calls", calls.Load())
				}
				root.fireOpenLaneResidueSweep()
			} else {
				go func() { defer close(done); root.fireOpenLaneResidueSweep() }()
				defer func() { close(resume); <-done }()
				testwait.Receive(t, "the sweep to reach the real Git boundary", entered)
				assertRetirementEvidenceBlocked(t, c, "environment")
				// Let the real sweep and control-environment disposal settle before
				// checking eligibility; deferred cleanup also releases failed REDs.
				resume <- struct{}{}
				<-done
			}
			if calls.Load() == 0 {
				t.Fatal("resumed sweep never performed Git work")
			}
			after, err := worktree.NewGitRunner(t.Context(), root.currentEnv())("worktree", "list", "--porcelain")
			if err != nil {
				t.Fatal(err)
			}
			if after != before {
				t.Fatalf("maintenance changed original registry: before %q after %q", before, after)
			}
			assertRetirementEvidenceEligible(t, c)
		})
	}
}

// The one-shot P3 open-sweep timer firing inside a real TryClaim preparing
// window is refused admission. Before the repair the callback returned with no
// live timer, so the retained environment obligation never got its pass. This
// case requires the refusal to synchronously re-arm the existing sweep timer so
// a later firing runs the real pass.
func TestRetirementAutonomousSweepRefusedRearms(t *testing.T) {
	cfg := worktreeTestSessionConfig()
	clk := agenttest.NewFakeClock()
	cfg.clock = clk
	r := newWorktreeRepoWithConfig(t, cfg)
	root := r.s
	c := retirementEvidenceController(t, root)
	assertRetirementEvidenceEligible(t, c)
	before, err := worktree.NewGitRunner(t.Context(), root.currentEnv())("worktree", "list", "--porcelain")
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	root.cfg.testOnly.worktreeGitRunner = func(ctx context.Context, env execenv.ExecutionEnvironment) worktree.GitRunner {
		next := worktree.NewGitRunner(ctx, env)
		return func(args ...string) (string, error) {
			calls.Add(1)
			return next(args...)
		}
	}
	claim, state, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("claim: %+v %v", state, err)
	}
	// The armed one-shot fires inside the preparing window and is refused.
	clk.Advance(laneSweepDelay)
	clk.Drain()
	if calls.Load() != 0 {
		t.Fatalf("refused sweep performed %d Git calls", calls.Load())
	}
	if err := c.Abort(claim, ""); err != nil {
		t.Fatal(err)
	}
	// The re-armed one-shot fires after the window closes and runs the real pass.
	clk.Advance(laneSweepDelay)
	clk.Drain()
	if calls.Load() == 0 {
		t.Fatal("re-armed sweep never performed Git work")
	}
	after, err := worktree.NewGitRunner(t.Context(), root.currentEnv())("worktree", "list", "--porcelain")
	if err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatalf("maintenance changed original registry: before %q after %q", before, after)
	}
	assertRetirementEvidenceEligible(t, c)
}

// The dedicated one-shot re-lock retry timer firing inside a real TryClaim
// preparing window is refused admission. Before the repair the callback
// returned with no live timer, so the retained pending re-lock never got its
// retry. This case requires the refusal to synchronously re-arm the existing
// retry timer so a later firing reclaims the original lane.
func TestRetirementAutonomousReLockRetryRefusedRearms(t *testing.T) {
	cfg := worktreeTestSessionConfig()
	clk := agenttest.NewFakeClock()
	cfg.clock = clk
	cfg.StateDir = t.TempDir()
	cfg.testOnly.minimalWorktreeToolRegistry = false
	mainRoot := t.TempDir()
	copyWorktreeBaseRepo(t, mainRoot)
	root := newSession(t, withDir(mainRoot), withConfig(cfg))
	r := &wtRepo{s: root, mainRoot: mainRoot, stateDir: cfg.StateDir}
	root.client.Register(&retirementDelegateAdapter{name: "openai"})
	result := root.createDelegate(t.Context(), delegateArgs{Task: "retained refused relock source", Isolation: "worktree"})
	if result.Err != nil {
		t.Fatal(result.Err)
	}
	retirementSettleDelegate(t, root, result)
	if result.Worktree == nil {
		t.Fatal("real isolated delegate omitted worktree")
	}
	lane := result.Worktree.Path
	original := delegateAggregateSnapshot(t, root.delegateController, result.DelegateID)
	c := retirementEvidenceController(t, root)
	assertRetirementEvidenceEligible(t, c)
	wtGit(t, r.mainRoot, "worktree", "unlock", lane)
	var calls atomic.Int32
	var failLock atomic.Bool
	failLock.Store(true)
	root.cfg.testOnly.worktreeGitRunner = func(ctx context.Context, env execenv.ExecutionEnvironment) worktree.GitRunner {
		next := worktree.NewGitRunner(ctx, env)
		return func(args ...string) (string, error) {
			calls.Add(1)
			if len(args) > 1 && args[0] == "worktree" && args[1] == "lock" && failLock.Load() {
				return "", errors.New("fixture Git lock refusal")
			}
			return next(args...)
		}
	}
	root.resumeReLockOwnLanes()
	root.mu.Lock()
	pending := slices.Clone(root.pendingReLock)
	root.mu.Unlock()
	if len(pending) != 1 || pending[0].delegateID != result.DelegateID || pending[0].path != lane {
		t.Fatalf("original pending retry: %+v", pending)
	}
	failLock.Store(false)
	// Isolate the dedicated retry timer from the P3 open sweep timer (a
	// top-level session's retry normally piggybacks on it), so the only
	// callback that can perform Git work is the re-armed retry itself.
	root.stopLaneResidueSweepTimer()
	root.armLaneReLockRetryTimer()

	// Park the real evidence pass inside its preparing window on the job
	// manager's own lock; the retained re-lock source keeps the grant refused.
	root.jobManager.mu.Lock()
	// A tripwire failure below must not leave the lock held: the session's
	// cleanup takes it, and would hang the package instead of failing the test.
	unlockJobs := sync.OnceFunc(root.jobManager.mu.Unlock)
	defer unlockJobs()
	type claimResult struct {
		claim *RetirementClaim
		state RetirementSnapshot
		err   error
	}
	resultCh := make(chan claimResult, 1)
	go func() {
		claim, state, err := c.TryClaim(true)
		resultCh <- claimResult{claim, state, err}
	}()
	// The evidence pass is parked on the owner lock held above, so the real
	// preparing phase is a stable state to wait for.
	testwait.Until(t, "real TryClaim preparing window", func() bool {
		return c.Snapshot().Phase == "preparing"
	})
	select {
	case r := <-resultCh:
		unlockJobs()
		t.Fatalf("real TryClaim completed before the timer fired: %+v", r)
	default:
	}
	// The armed retry fires inside the preparing window and is refused.
	beforeRefused := calls.Load()
	clk.Advance(laneSweepDelay)
	clk.Drain()
	unlockJobs()
	if got := calls.Load(); got != beforeRefused {
		t.Fatalf("refused relock retry performed %d Git calls", got-beforeRefused)
	}
	res := <-resultCh
	if res.err != nil || res.claim != nil {
		t.Fatalf("retained relock source escaped preparing: %+v %v", res.state, res.err)
	}
	root.mu.Lock()
	retained := slices.Clone(root.pendingReLock)
	root.mu.Unlock()
	if !reflect.DeepEqual(pending, retained) {
		t.Fatalf("refused retry consumed original source: %+v", retained)
	}
	if entry := r.porcelainEntry(t, lane); entry.Locked {
		t.Fatal("refused retry changed original lane")
	}

	// The re-armed retry fires after the window closes and reclaims the lane.
	calls.Store(0)
	clk.Advance(laneSweepDelay)
	clk.Drain()
	if calls.Load() == 0 {
		t.Fatal("re-armed relock retry never performed Git work")
	}
	if entry := r.porcelainEntry(t, lane); !entry.Locked || entry.LockReason != worktree.FormatDelegateMarker(result.DelegateID, root.ID()) {
		t.Fatalf("original lane not reclaimed: %+v", entry)
	}
	if current := delegateAggregateSnapshot(t, root.delegateController, result.DelegateID); !reflect.DeepEqual(original, current) {
		t.Fatal("retirement/relock changed original delegate source")
	}
	assertRetirementEvidenceEligible(t, c)
}

func TestRetirementAutonomousReLock(t *testing.T) {
	for _, order := range []string{"claim-first", "resume-first", "pending-retry", "retry-first"} {
		t.Run(order, func(t *testing.T) {
			cfg := worktreeTestSessionConfig()
			cfg.clock = agenttest.NewFakeClock()
			cfg.StateDir = t.TempDir()
			cfg.testOnly.minimalWorktreeToolRegistry = false
			mainRoot := t.TempDir()
			copyWorktreeBaseRepo(t, mainRoot)
			root := newSession(t, withDir(mainRoot), withConfig(cfg))
			r := &wtRepo{s: root, mainRoot: mainRoot, stateDir: cfg.StateDir}
			root.client.Register(&retirementDelegateAdapter{name: "openai"})
			result := root.createDelegate(t.Context(), delegateArgs{Task: "retained relock source", Isolation: "worktree"})
			if result.Err != nil {
				t.Fatal(result.Err)
			}
			retirementSettleDelegate(t, root, result)
			if result.Worktree == nil {
				t.Fatal("real isolated delegate omitted worktree")
			}
			lane := result.Worktree.Path
			original := delegateAggregateSnapshot(t, root.delegateController, result.DelegateID)
			c := retirementEvidenceController(t, root)
			assertRetirementEvidenceEligible(t, c)
			wtGit(t, r.mainRoot, "worktree", "unlock", lane)
			entered, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			var failLock atomic.Bool
			var pause atomic.Bool
			pause.Store(order == "resume-first")
			failLock.Store(order == "pending-retry" || order == "retry-first")
			root.cfg.testOnly.worktreeGitRunner = func(ctx context.Context, env execenv.ExecutionEnvironment) worktree.GitRunner {
				next := worktree.NewGitRunner(ctx, env)
				return func(args ...string) (string, error) {
					calls.Add(1)
					if pause.CompareAndSwap(true, false) {
						close(entered)
						<-resume
					}
					if len(args) > 1 && args[0] == "worktree" && args[1] == "lock" && failLock.Load() {
						return "", errors.New("fixture Git lock refusal")
					}
					return next(args...)
				}
			}
			switch order {
			case "claim-first":
				claim, state, err := c.TryClaim(true)
				if err != nil || claim == nil {
					t.Fatalf("claim: %+v, %v", state, err)
				}
				root.resumeReLockOwnLanes()
				if err := c.Abort(claim, ""); err != nil {
					t.Fatal(err)
				}
				if calls.Load() != 0 {
					t.Fatalf("refused relock performed %d Git calls", calls.Load())
				}
				if entry := r.porcelainEntry(t, lane); entry.Locked {
					t.Fatal("refused relock changed original lane")
				}
				root.resumeReLockOwnLanes()
			case "resume-first":
				go func() { defer close(done); root.resumeReLockOwnLanes() }()
				defer func() { close(resume); <-done }()
				testwait.Receive(t, "the resume to reach the real Git boundary", entered)
				assertRetirementEvidenceBlocked(t, c, "environment")
				resume <- struct{}{}
				<-done
			default:
				root.resumeReLockOwnLanes()
				root.mu.Lock()
				pending := slices.Clone(root.pendingReLock)
				root.mu.Unlock()
				if len(pending) != 1 || pending[0].delegateID != result.DelegateID || pending[0].path != lane {
					t.Fatalf("original pending retry: %+v", pending)
				}
				if order == "pending-retry" {
					assertRetirementEvidenceBlocked(t, c, "environment")
				}
				root.mu.Lock()
				retained := slices.Clone(root.pendingReLock)
				root.mu.Unlock()
				if !reflect.DeepEqual(pending, retained) {
					t.Fatalf("claim consumed retry: %+v", retained)
				}
				failLock.Store(false)
				if order == "retry-first" {
					pause.Store(true)
					go func() { defer close(done); root.fireLaneReLockRetry() }()
					defer func() { close(resume); <-done }()
					testwait.Receive(t, "the retry to reach the real Git boundary", entered)
					root.mu.Lock()
					drained := len(root.pendingReLock) == 0
					root.mu.Unlock()
					if !drained {
						t.Fatal("retry barrier precedes pending-source drain")
					}
					assertRetirementEvidenceBlocked(t, c, "environment")
					resume <- struct{}{}
					<-done
				} else {
					root.fireLaneReLockRetry()
				}
			}
			if entry := r.porcelainEntry(t, lane); !entry.Locked || entry.LockReason != worktree.FormatDelegateMarker(result.DelegateID, root.ID()) {
				t.Fatalf("original lane not reclaimed: %+v", entry)
			}
			if current := delegateAggregateSnapshot(t, root.delegateController, result.DelegateID); !reflect.DeepEqual(original, current) {
				t.Fatal("retirement/relock changed original delegate source")
			}
			assertRetirementEvidenceEligible(t, c)
		})
	}
}

// TestRetirementClaimAfterFirstTurnAwaitsInFlightNamer is the deterministic
// regression for #1879: launchInitialPromptNamer (session_namer.go) starts
// the session namer in its own goroutine and never joins it before the
// triggering ProcessInput returns, while that goroutine correctly holds an
// "autonomous" blocker (session_retirement_evidence.go) until it settles.
// retirementClaimAfterFirstTurn is the one place assertRetirementEvidenceEligible
// and TestRetirementSafetyDetachedLifetime's own raw eligibility check both
// wait for it; this exercises that shared function directly, so reverting its
// wait reproduces both #1879 occurrences (2 of the 4 named tests / round 1's
// and round 2's CI failures) at once.
//
// The test runs in a synctest bubble so its first Wait reaches a stable
// interleaving: the real namer is blocked on release, and the claim goroutine
// is blocked in retirementClaimAfterFirstTurn's sendersWG.Wait. A version that
// skips that wait runs TryClaim and fills resultCh before the first Wait
// returns, proving the shared helper is the seam under test. After release, a
// second Wait drains both goroutines before the eligible claim is checked.
func TestRetirementClaimAfterFirstTurnAwaitsInFlightNamer(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		root := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir()}), withSteps(func(llm.Request) llm.Response {
			return agenttest.FinalResponse("turn settled")
		}))
		c := retirementEvidenceController(t, root)
		held, release := make(chan struct{}), make(chan struct{})
		var releaseOnce sync.Once
		releaseNamer := func() { releaseOnce.Do(func() { close(release) }) }
		t.Cleanup(releaseNamer) // never leak the namer goroutine on an earlier Fatal
		namer := llm.NewClient()
		namer.Register(&agenttest.ScriptedAdapter{Provider: root.currentProfile().CheapProvider(), Responder: func(llm.Request) llm.Response {
			close(held)
			<-release
			return llm.Response{Message: llm.Assistant(`{"name":"Named After Release"}`)}
		}})
		updateSessionTestConfig(root, func(cfg *testConfig) { cfg.namerClient = namer })
		if _, err := root.ProcessInput(context.Background(), "first turn", nil); err != nil {
			t.Fatal(err)
		}
		<-held // the namer goroutine is provably still in flight right here

		type outcome struct {
			claim *RetirementClaim
			state RetirementSnapshot
			err   error
		}
		resultCh := make(chan outcome, 1)
		go func() {
			claim, state, err := retirementClaimAfterFirstTurn(root, c)
			resultCh <- outcome{claim, state, err}
		}()
		synctest.Wait()
		select {
		case res := <-resultCh:
			t.Fatalf("claim settled while the namer was still held in flight: %+v %v", res.state, res.err)
		default:
		}

		releaseNamer()
		synctest.Wait()
		res := <-resultCh
		if res.err != nil || res.claim == nil {
			t.Fatalf("claim blocked eligibility after the namer released: %+v %v", res.state, res.err)
		}
		if err := c.Abort(res.claim, ""); err != nil {
			t.Fatal(err)
		}
	})
}

func TestRetirementAutonomousActiveGoal(t *testing.T) {
	t.Parallel()
	root := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir()}), withAdapter(newFakeAdapter("openai", func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(llm.ToolCallData{ID: "goal-settle", Name: "update_goal", Type: "function", Arguments: []byte(`{"status":"complete","intent":"settling original goal"}`)})
	}, func(llm.Request) llm.Response { return agenttest.FinalResponse("settled") })))
	c := retirementEvidenceController(t, root)
	if _, err := root.SetGoal(context.Background(), "original-goal"); err != nil {
		t.Fatal(err)
	}
	assertRetirementEvidenceBlocked(t, c, "autonomous")
	if _, err := root.ProcessInput(context.Background(), "complete", nil); err != nil {
		t.Fatal(err)
	}
	if got := root.Meta().Goal; got == nil || got.Objective != "original-goal" || got.Status != "complete" {
		t.Fatalf("original goal not settled by tool: %+v", got)
	}
	assertRetirementEvidenceEligible(t, c)
}

func TestRetirementAutonomousNaming(t *testing.T) {
	t.Parallel()
	for _, source := range []string{"prompt", "compaction"} {
		for _, order := range []string{"claim-first", "launch-first", "pre-attach"} {
			t.Run(source+"/"+order, func(t *testing.T) {
				root := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir()}))
				entered, resume := make(chan struct{}), make(chan struct{})
				var calls atomic.Int32
				namer := llm.NewClient()
				namer.Register(&agenttest.ScriptedAdapter{Provider: root.currentProfile().CheapProvider(), Responder: func(llm.Request) llm.Response {
					calls.Add(1)
					if order != "claim-first" {
						close(entered)
						<-resume
					}
					return llm.Response{Message: llm.Assistant(`{"name":"Original Naming Result"}`)}
				}})
				updateSessionTestConfig(root, func(cfg *testConfig) { cfg.namerClient = namer })
				launch := func() {
					if source == "prompt" {
						root.launchInitialPromptNamer(context.Background(), "original naming input")
					} else {
						root.launchCompactionNamer(context.Background(), schema.Turn{Kind: schema.TurnSummary, Message: llm.Assistant("original naming summary")})
					}
				}
				var c *RetirementController
				if order != "pre-attach" {
					c = retirementEvidenceController(t, root)
				}
				if order == "claim-first" {
					claim, state, err := c.TryClaim(true)
					if err != nil || claim == nil {
						t.Fatalf("claim: %+v %v", state, err)
					}
					before := root.Meta()
					launch()
					root.sendersWG.Wait()
					after := root.Meta()
					if err := c.Abort(claim, ""); err != nil {
						t.Fatal(err)
					}
					if calls.Load() != 0 || before.Name != after.Name || before.NameSource != after.NameSource {
						t.Fatalf("claim launched naming effects: calls=%d before=%+v after=%+v", calls.Load(), before, after)
					}
					return
				}
				launch()
				<-entered // scripted external provider is holding the actual naming call
				if c == nil {
					c = retirementEvidenceController(t, root)
				}
				claim, state, err := c.TryClaim(true)
				close(resume)
				root.sendersWG.Wait() // real naming writes/event/autosave have settled
				if claim != nil {
					if err := c.Abort(claim, ""); err != nil {
						t.Fatal(err)
					}
				}
				if err != nil || claim != nil {
					t.Fatalf("naming work escaped: %+v %v", state, err)
				}
				if calls.Load() != 1 || root.Meta().Name != "Original Naming Result" {
					t.Fatalf("original naming call did not settle: calls=%d meta=%+v", calls.Load(), root.Meta())
				}
				assertRetirementEvidenceEligible(t, c)
			})
		}
	}
}

func TestRetirementAutonomousNotificationRetryWake(t *testing.T) {
	t.Parallel()
	for _, attachBefore := range []bool{true, false} {
		t.Run(fmt.Sprintf("attach-before=%t", attachBefore), func(t *testing.T) {
			retirementNotificationRetryWake(t, attachBefore)
		})
	}
}

func retirementNotificationRetryWake(t *testing.T, attachBefore bool) {
	t.Helper()
	clk := agenttest.NewFakeClockAt(time.Unix(1_700_000_000, 0))
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("original notification settled") })
	root := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), clock: clk}), withAdapter(adapter))
	var c *RetirementController
	if attachBefore {
		c = retirementEvidenceController(t, root)
	}
	entered, resume := make(chan struct{}), make(chan struct{})
	var armed atomic.Bool
	var wakes atomic.Int32
	root.SetNotifyFunc(func() {
		wakes.Add(1)
		if armed.CompareAndSwap(true, false) {
			close(entered)
			<-resume
		}
	})
	rec, err := root.jobManager.createShell(createShellOpts{Command: "original-retry-shell"})
	if err != nil {
		t.Fatal(err)
	}
	if err := root.jobManager.finalize(rec.JobID, jobstore.StatusCompleted, "fixture-settled", nil); err != nil {
		t.Fatal(err)
	}
	before, err := root.jobManager.loadStoredJob(rec.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if before == nil || before.NotifyState != jobstore.NotifyPending || before.TerminalGen == "" {
		t.Fatalf("source not armed: %+v", before)
	}
	// Existing drain/requeue owner APIs retain this exact terminal source and
	// arm its actual backoff path; no test writes retry flags or queue entries.
	original := root.drainJobNotifications()
	if len(original) != 1 || original[0].JobID != rec.JobID {
		t.Fatalf("source notification missing: %+v", original)
	}
	root.requeueJobNotifications(original)
	clk.BlockUntil(1)
	if attachBefore {
		c.mu.Lock()
		c.eligibleSince = clk.Now()
		c.mu.Unlock()
	}
	wakesBefore := wakes.Load()
	armed.Store(true)
	clk.Advance(backoff.InitialDelay)
	<-entered // the retry cleared active and is still inside its external wake
	if attachBefore {
		state := c.Snapshot()
		want := []RetirementBlocker{{Category: "notification", SessionID: root.ID()}}
		if !reflect.DeepEqual(state.Blockers, want) || !state.EligibleSince.IsZero() {
			t.Errorf("current retry did not hold admission and clear idle eligibility: %+v", state)
		}
	}
	root.pendingJobNotifsMu.Lock()
	retry := root.jobNotifs.RetryState()
	active, delay := retry.Active(), retry.Delay()
	root.pendingJobNotifsMu.Unlock()
	if active || delay != 2*backoff.InitialDelay || wakes.Load() != wakesBefore+1 {
		t.Errorf("current retry did not wake and advance backoff: active=%v delay=%v wakes=%d before=%d", active, delay, wakes.Load(), wakesBefore)
	}
	if !attachBefore {
		c = retirementEvidenceController(t, root)
	}
	if _, err := root.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		close(resume)
		clk.Drain()
		t.Fatal(err)
	}
	settled, err := root.jobManager.loadStoredJob(rec.JobID)
	if err != nil {
		close(resume)
		clk.Drain()
		t.Fatal(err)
	}
	claim, state, claimErr := c.TryClaim(true)
	close(resume)
	clk.Drain()
	root.SetNotifyFunc(nil)
	if claim != nil {
		if err := c.Abort(claim, ""); err != nil {
			t.Fatal(err)
		}
	}
	if got := settled; got == nil || got.TerminalGen != before.TerminalGen || got.NotifyState != jobstore.NotifyDelivered {
		t.Fatalf("original receipt not settled: %+v", got)
	}
	if !requestsContain(adapter.Requests(), rec.JobID) || root.peekNotifications() != 0 {
		t.Fatal("original source did not actually reach provider and settle")
	}
	if claimErr != nil || claim != nil {
		t.Fatalf("unsettled retry wake escaped: %+v %v", state, claimErr)
	}
	assertRetirementEvidenceEligible(t, c)
}

func TestRetirementAutonomousNotificationRetryEmptySource(t *testing.T) {
	t.Parallel()
	for _, settlement := range []string{"status-consume", "notification-turn"} {
		t.Run(settlement, func(t *testing.T) {
			clk := agenttest.NewFakeClockAt(time.Unix(1_700_000_000, 0))
			adapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("first settled") }, func(llm.Request) llm.Response { return agenttest.FinalResponse("second settled") })
			root := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), clock: clk}), withAdapter(adapter))
			c := retirementEvidenceController(t, root)
			var wakes atomic.Int32
			root.SetNotifyFunc(func() { wakes.Add(1) })
			armSource := func() string {
				t.Helper()
				rec, err := root.jobManager.createShell(createShellOpts{Command: "retry-rearm-shell"})
				if err != nil {
					t.Fatal(err)
				}
				if err := root.jobManager.finalize(rec.JobID, jobstore.StatusCompleted, "fixture-settled", nil); err != nil {
					t.Fatal(err)
				}
				queued := root.drainJobNotifications()
				if len(queued) != 1 || queued[0].JobID != rec.JobID {
					t.Fatalf("source queue: %+v", queued)
				}
				root.requeueJobNotifications(queued)
				return rec.JobID
			}
			jobID := armSource()
			before, err := root.jobManager.loadStoredJob(jobID)
			if err != nil {
				t.Fatal(err)
			}
			wantState := jobstore.NotifyDelivered
			if settlement == "status-consume" {
				call := llm.ToolCallData{ID: "original-status-consume", Name: "job_status", Arguments: []byte(`{"job_id":` + mustJSONString(jobID) + `}`)}
				result := root.reg.ExecuteCall(context.Background(), root.env, call)
				if result.IsError {
					t.Fatal(result.Output)
				}
				if err := root.persistToolResults(context.Background(), []llm.ToolCallData{call}, []tooldefs.ExecResult{result}); err != nil {
					t.Fatal(err)
				}
				wantState = jobstore.NotifyConsumed
			} else if _, err := root.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
				t.Fatal(err)
			}
			after, err := root.jobManager.loadStoredJob(jobID)
			if err != nil {
				t.Fatal(err)
			}
			if got := after; got == nil || got.TerminalGen != before.TerminalGen || got.NotifyState != wantState || root.peekNotifications() != 0 {
				t.Fatalf("original receipt not settled: %+v", got)
			}
			if settlement == "status-consume" {
				// Consumption does not reset the retry. Its original generation
				// remains scheduled, so a preparing claim must not hide it.
				assertRetirementEvidenceBlocked(t, c, "notification")
				clk.Advance(backoff.InitialDelay)
				clk.Drain()
			}
			claim, state, err := c.TryClaim(true)
			if err != nil || claim == nil {
				t.Fatalf("empty settled retry claim: %+v %v", state, err)
			}
			// A notification turn invalidates its retry generation. Fire that
			// stale callback behind real admission, then Abort and arm new work.
			clk.Advance(backoff.InitialDelay)
			clk.Drain()
			root.pendingJobNotifsMu.Lock()
			retry := root.jobNotifs.RetryState()
			active := retry.Active()
			root.pendingJobNotifsMu.Unlock()
			if err := c.Abort(claim, ""); err != nil {
				t.Fatal(err)
			}
			if active {
				t.Fatal("refused stale callback left retry active")
			}
			secondID := armSource()
			beforeWake := wakes.Load()
			clk.Advance(backoff.InitialDelay)
			clk.Drain()
			if wakes.Load() != beforeWake+1 {
				t.Fatalf("retry did not rearm after Abort: before=%d after=%d", beforeWake, wakes.Load())
			}
			if _, err := root.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
				t.Fatal(err)
			}
			if !requestsContain(adapter.Requests(), secondID) {
				t.Fatal("rearmed original source did not reach provider")
			}
			assertRetirementEvidenceEligible(t, c)
		})
	}
}

// Two real retry callbacks overlap: the first begins before controller
// attachment, the second after. Each original source settles through an actual
// notification turn while its callback remains paused; the later callback
// settles first, and eligibility requires the last callback's return.
func TestRetirementAutonomousNotificationRetryOverlap(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClockAt(time.Unix(1_700_000_000, 0))
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("first overlapping source settled") }, func(llm.Request) llm.Response { return agenttest.FinalResponse("second overlapping source settled") })
	root := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), clock: clk}), withAdapter(adapter))
	entered := []chan struct{}{make(chan struct{}), make(chan struct{})}
	resume := []chan struct{}{make(chan struct{}), make(chan struct{})}
	defer func() {
		for _, ch := range resume {
			select {
			case <-ch:
			default:
				close(ch)
			}
		}
		clk.Drain()
		root.SetNotifyFunc(nil)
	}()
	var gate atomic.Int32
	root.SetNotifyFunc(func() {
		if selected := gate.Swap(0); selected != 0 {
			close(entered[selected-1])
			<-resume[selected-1]
		}
	})
	armSource := func() (string, string) {
		t.Helper()
		rec, err := root.jobManager.createShell(createShellOpts{Command: "original-overlapping-retry-shell"})
		if err != nil {
			t.Fatal(err)
		}
		if err := root.jobManager.finalize(rec.JobID, jobstore.StatusCompleted, "fixture-settled", nil); err != nil {
			t.Fatal(err)
		}
		stored, err := root.jobManager.loadStoredJob(rec.JobID)
		if err != nil {
			t.Fatal(err)
		}
		if stored == nil || stored.NotifyState != jobstore.NotifyPending {
			t.Fatalf("overlapping source not armed: %+v", stored)
		}
		queued := root.drainJobNotifications()
		if len(queued) != 1 || queued[0].JobID != rec.JobID {
			t.Fatalf("overlapping source queue: %+v", queued)
		}
		root.requeueJobNotifications(queued)
		return rec.JobID, stored.TerminalGen
	}
	var c *RetirementController
	for i := range 2 {
		jobID, terminalGen := armSource()
		gate.Store(int32(i + 1))
		clk.BlockUntil(1)
		clk.Advance(backoff.InitialDelay)
		retirementAwait(t, entered[i])
		if c == nil {
			// The first callback began without a controller; attachment must
			// still observe its outstanding registration.
			c = retirementEvidenceController(t, root)
		}
		assertRetirementEvidenceBlocked(t, c, "notification")
		beforeRequests := len(adapter.Requests())
		if _, err := root.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
			t.Fatal(err)
		}
		settled, err := root.jobManager.loadStoredJob(jobID)
		if err != nil {
			t.Fatal(err)
		}
		if got := settled; got == nil || got.TerminalGen != terminalGen || got.NotifyState != jobstore.NotifyDelivered || root.peekNotifications() != 0 {
			t.Fatalf("original overlapping receipt not settled: %+v", got)
		}
		if !requestsContain(adapter.Requests()[beforeRequests:], jobID) {
			t.Fatal("original overlapping source did not reach provider")
		}
		// The paused callback outlives its own source's settlement.
		assertRetirementEvidenceBlocked(t, c, "notification")
	}
	// Settle the later (post-attach) callback first.
	close(resume[1])
	testwait.Until(t, "later notification callback settlement", func() bool {
		root.pendingJobNotifsMu.Lock()
		defer root.pendingJobNotifsMu.Unlock()
		return root.jobNotifyCallbacks == 1
	})
	assertRetirementEvidenceBlocked(t, c, "notification")
	close(resume[0])
	clk.Drain()
	root.pendingJobNotifsMu.Lock()
	remaining := root.jobNotifyCallbacks
	root.pendingJobNotifsMu.Unlock()
	if remaining != 0 {
		t.Fatalf("settled callbacks retained %d registrations", remaining)
	}
	assertRetirementEvidenceEligible(t, c)
}

// A one-shot notification retry callback that fires inside a real TryClaim
// preparing window is refused admission. Before the repair it returned with
// The retry rail still armed and no live timer, so the backoff chain was
// dead once the window closed. This case requires the refusal to clear the
// armed flag and synchronously re-arm the one-shot, so the next firing wakes
// delivery of the original source.
func TestRetirementAutonomousNotificationRetryRefusedRearms(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClockAt(time.Unix(1_700_000_000, 0))
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("refused-retry source settled") })
	root := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), clock: clk}), withAdapter(adapter))
	c := retirementEvidenceController(t, root)
	var wakes atomic.Int32
	root.SetNotifyFunc(func() { wakes.Add(1) })

	rec, err := root.jobManager.createShell(createShellOpts{Command: "refused-retry-shell"})
	if err != nil {
		t.Fatal(err)
	}
	if err := root.jobManager.finalize(rec.JobID, jobstore.StatusCompleted, "fixture-settled", nil); err != nil {
		t.Fatal(err)
	}
	before, err := root.jobManager.loadStoredJob(rec.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if before == nil || before.NotifyState != jobstore.NotifyPending || before.TerminalGen == "" {
		t.Fatalf("source not armed: %+v", before)
	}
	queued := root.drainJobNotifications()
	if len(queued) != 1 || queued[0].JobID != rec.JobID {
		t.Fatalf("source notification missing: %+v", queued)
	}
	root.requeueJobNotifications(queued)
	clk.BlockUntil(1)

	// Park the real evidence pass inside its preparing window on the job
	// manager's own lock; the live pending source keeps the grant refused.
	root.jobManager.mu.Lock()
	// A tripwire failure below must not leave the lock held: the session's
	// cleanup takes it, and would hang the package instead of failing the test.
	unlockJobs := sync.OnceFunc(root.jobManager.mu.Unlock)
	defer unlockJobs()
	type claimResult struct {
		claim *RetirementClaim
		state RetirementSnapshot
		err   error
	}
	resultCh := make(chan claimResult, 1)
	go func() {
		claim, state, err := c.TryClaim(true)
		resultCh <- claimResult{claim, state, err}
	}()
	// The evidence pass is parked on the owner lock held above, so the real
	// preparing phase is a stable state to wait for.
	testwait.Until(t, "real TryClaim preparing window", func() bool {
		return c.Snapshot().Phase == "preparing"
	})
	// The armed one-shot fires now and is refused for the whole window.
	clk.Advance(backoff.InitialDelay)
	clk.Drain()
	unlockJobs()
	res := <-resultCh
	if res.err != nil || res.claim != nil {
		t.Fatalf("pending source escaped preparing: %+v %v", res.state, res.err)
	}

	// The re-armed one-shot fires after the window closes and wakes delivery of
	// the original source.
	beforeWake := wakes.Load()
	clk.Advance(backoff.InitialDelay)
	clk.Drain()
	if wakes.Load() != beforeWake+1 {
		t.Fatalf("re-armed retry did not fire: before=%d after=%d", beforeWake, wakes.Load())
	}
	if _, err := root.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatal(err)
	}
	settled, err := root.jobManager.loadStoredJob(rec.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if got := settled; got == nil || got.TerminalGen != before.TerminalGen || got.NotifyState != jobstore.NotifyDelivered {
		t.Fatalf("original receipt not settled: %+v", got)
	}
	if !requestsContain(adapter.Requests(), rec.JobID) || root.peekNotifications() != 0 {
		t.Fatal("original source did not reach provider and settle")
	}
	assertRetirementEvidenceEligible(t, c)
}

func TestRetirementAutonomousNamingOverlap(t *testing.T) {
	t.Parallel()
	root := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir()}))
	firstIn, secondIn := make(chan struct{}), make(chan struct{})
	firstResume, secondResume := make(chan struct{}), make(chan struct{})
	defer func() {
		for _, ch := range []chan struct{}{firstResume, secondResume} {
			select {
			case <-ch:
			default:
				close(ch)
			}
		}
	}()
	var calls atomic.Int32
	namer := llm.NewClient()
	namer.Register(&agenttest.ScriptedAdapter{Provider: root.currentProfile().CheapProvider(), Responder: func(llm.Request) llm.Response {
		if calls.Add(1) == 1 {
			close(firstIn)
			<-firstResume
			return llm.Response{Message: llm.Assistant(`{"name":"First Prompt Result"}`)}
		}
		close(secondIn)
		<-secondResume
		return llm.Response{Message: llm.Assistant(`{"name":"Second Compaction Result"}`)}
	}})
	updateSessionTestConfig(root, func(cfg *testConfig) { cfg.namerClient = namer })
	root.launchInitialPromptNamer(context.Background(), "first original prompt")
	<-firstIn
	c := retirementEvidenceController(t, root)
	root.launchCompactionNamer(context.Background(), schema.Turn{Kind: schema.TurnSummary, Message: llm.Assistant("second original summary")})
	<-secondIn
	close(secondResume) // later-started attempt settles before original attempt
	// Observe the real owner transition, never fabricate its count or use a
	// wall-clock delay as evidence that the later attempt finished.
	testwait.Until(t, "second naming attempt settlement", func() bool {
		root.mu.Lock()
		defer root.mu.Unlock()
		return root.naming.Status().Pending == 1
	})
	before := root.Meta()
	claim, state, err := c.TryClaim(true)
	close(firstResume)
	root.sendersWG.Wait()
	if claim != nil {
		if err := c.Abort(claim, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err != nil || claim != nil {
		t.Fatalf("overlapping naming escaped after partial settlement: %+v %v", state, err)
	}
	if before.Name != "Second Compaction Result" || root.Meta().Name != before.Name || root.Meta().NameSource != naming.SourceCompaction {
		t.Fatal("late prompt clobbered original settled compaction result")
	}
	root.mu.Lock()
	sticky := root.naming.Status().PromptPending
	root.mu.Unlock()
	if !sticky {
		t.Fatal("successful prompt attempt lost original sticky promptPending semantics")
	}
	assertRetirementEvidenceEligible(t, c)
}
