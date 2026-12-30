package agent

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/delegatestore"
)

// retirementFileBarrierTripwire bounds the two waits in retirementPauseFileRead.
// Neither is the fixture's rendezvous: reaching the FIFO open spans the
// operation's own path to its read — locks, evidence assembly and the open
// itself — while the writer goroutine only pairs with that read, and joining
// the resumed operation after the original bytes are restored spans the rest of
// the operation. No fixture channel bounds either wait past its own observation,
// and no production deadline bounds either. A correct operation crosses both in
// milliseconds at rest, so 30s is a hang guard and matches this package's
// standing whole-operation tripwire for in-process work (stallHandshakeTimeout,
// retirementCreateBarrierTripwire, retirementColdClaimTripwire,
// stalledRefreshTripwire). The inline 10s that each replaces was sized as if
// the wait were the rendezvous it follows, not the operation around it.
const retirementFileBarrierTripwire = 30 * time.Second

// Pause an actual read of fixture-owned persisted bytes. The original inode is
// restored before releasing the reader, so subsequent durable writes/readback
// use the real original writer and file, not a synthetic persistence result.
func retirementPauseFileRead(t *testing.T, path string, run func() error) func() {
	t.Helper()
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	backup := path + ".retirement-read-backup"
	if err := os.Rename(path, backup); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("mkfifo", path).CombinedOutput(); err != nil {
		os.Rename(backup, path)
		t.Fatalf("mkfifo: %s %v", out, err)
	}
	done := make(chan error, 1)
	go func() { done <- run() }()
	type opened struct {
		file *os.File
		err  error
	}
	ready := make(chan opened, 1)
	go func() { f, err := os.OpenFile(path, os.O_WRONLY, 0); ready <- opened{f, err} }()
	var writer *os.File
	select {
	case got := <-ready:
		if got.err != nil {
			t.Fatal(got.err)
		}
		writer = got.file
	case err := <-done:
		t.Fatalf("operation failed before read barrier: %v", err)
	case <-time.After(retirementFileBarrierTripwire):
		t.Fatal("operation did not reach read barrier")
	}
	var once sync.Once
	finish := func() {
		once.Do(func() {
			if err := os.Remove(path); err != nil {
				t.Error(err)
			}
			if err := os.Rename(backup, path); err != nil {
				t.Error(err)
			}
			if _, err := writer.Write(before); err != nil {
				t.Error(err)
			}
			if err := writer.Close(); err != nil {
				t.Error(err)
			}
			select {
			case err := <-done:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(retirementFileBarrierTripwire):
				t.Error("resumed source did not finish")
			}
		})
	}
	t.Cleanup(finish)
	return finish
}

func TestRetirementDelegateOutcomeAcknowledgementAdmittedFirst(t *testing.T) {
	t.Parallel()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	d := retirementIdleDelegate(t, root)
	if err := root.reclaimDelegateRuntimeCapacity(tree.maxRetainedTerminal); err != nil {
		t.Fatal(err)
	}
	r, err := tree.ReserveStart(rootDelegateActor(root.ID()), d.DelegateID)
	if err != nil {
		t.Fatal(err)
	}
	started, err := tree.CommitStart(r)
	if err != nil {
		t.Fatal(err)
	}
	plans, err := tree.FailCommittedRestart(started.lease, delegatePermanentStartFailure(errors.New("ack-outcome-sentinel"), "construction_failed"))
	if err != nil || len(plans.deliveries) != 1 {
		t.Fatalf("outcome: %v", err)
	}
	original := plans.deliveries[0]
	before, err := tree.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	finish := retirementPauseFileRead(t, transcriptPath(root.stateDir, root.ID()), func() error { return root.executeDelegateMutationPlans(plans) })
	defer finish()
	tree.mu.Lock()
	var exact *delegateDeliveryAdmission
	for _, receipt := range tree.deliveries {
		if receipt.token.deliveryID == original.deliveryID {
			exact = receipt
		}
	}
	tree.mu.Unlock()
	if exact == nil {
		t.Fatal("persistence barrier was reached without original admitted delivery receipt")
	}
	claim, state, err := c.TryClaim(true)
	if err != nil || claim != nil {
		t.Fatalf("in-flight outcome acknowledgement admitted retirement: %+v %v", state, err)
	}
	after, err := tree.store.Load()
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("paused acknowledgement changed original source records: %v", err)
	}
	finish()
	after, err = tree.store.Load()
	if err != nil || !slices.ContainsFunc(after, func(e delegatestore.Event) bool {
		return e.DelegateID == d.DelegateID && e.DeliveryAcknowledged != nil && e.DeliveryAcknowledged.DeliveryID == original.deliveryID
	}) {
		t.Fatalf("original outcome not acknowledged: %v", err)
	}
	tree.mu.Lock()
	remaining := tree.deliveries[exact.token.processID]
	tree.mu.Unlock()
	if remaining != nil {
		t.Fatal("exact receipt did not settle")
	}
	if _, err := root.ProcessInput(context.Background(), "consume-ack-sentinel", nil); err != nil {
		t.Fatal(err)
	}
	claim, state, err = retirementClaimAfterFirstTurn(root, c)
	if err != nil || claim == nil {
		t.Fatalf("settled acknowledgement blocks: %+v %v", state, err)
	}
	c.Abort(claim, "")
}

func TestRetirementDelegateStopDriverHandoff(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"stop driver"} {
		t.Run(mode, func(t *testing.T) {
			root, tree, c := newRetirementDelegateController(t)
			defer root.Close()
			d := retirementIdleDelegate(t, root)
			adapter := &retirementModelBarrier{name: "openai", sessionID: d.ChildSessionID, entered: make(chan struct{}), resume: make(chan struct{})}
			var release sync.Once
			defer release.Do(func() { close(adapter.resume) })
			root.client.Register(adapter)
			if result := (delegateRuntime{owner: root}).send(context.Background(), d.DelegateID, "stop-handoff-sentinel", 0).result; result.Err != nil {
				t.Fatal(result.Err)
			}
			retirementAwait(t, adapter.entered)
			tree.mu.Lock()
			lease := tree.live[d.DelegateID].binding.Lease()
			tree.mu.Unlock()
			work, err := tree.BeginShellWork(lease)
			if err != nil {
				t.Fatal(err)
			}
			defer tree.AbortShellWork(work)
			var stop *delegateStopState
			var driver *delegateStopDriver
			result, cancel, plans, err := tree.StopSubtreeAndDrive(context.Background(), rootDelegateActor(root.ID()), d.DelegateID)
			if err != nil {
				t.Fatal(err)
			}
			stop = tree.stopForResult(result)
			executeDelegateCancelPlan(cancel)
			if err := root.executeDelegateMutationPlans(plans); err != nil {
				t.Fatal(err)
			}
			tree.mu.Lock()
			if stop == nil {
				stop = tree.stop
			}
			if stop != nil {
				driver = stop.driver
			}
			exactWork := tree.work[work.processID] != nil && tree.work[work.processID].owner == lease
			_, trackedWork := stop.work[work]
			tree.mu.Unlock()
			if stop == nil || !exactWork || !trackedWork || mode == "stop driver" && driver == nil {
				t.Fatal("stop handoff did not retain original registration/generation/driver owner")
			}
			before, err := tree.store.Load()
			if err != nil {
				t.Fatal(err)
			}
			claim, state, err := c.TryClaim(true)
			if err != nil || claim != nil {
				t.Fatalf("paused %s admitted retirement: %+v %v", mode, state, err)
			}
			after, err := tree.store.Load()
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatalf("retirement changed original stop records: %v", err)
			}
			release.Do(func() { close(adapter.resume) })
			if err := tree.AbortShellWork(work); err != nil {
				t.Fatal(err)
			}
			retirementAwait(t, driver.done)
			if driver.err != nil {
				t.Fatal(driver.err)
			}
			// The driver releases the handoff's retirement lease before it
			// publishes done, so the settled stop must not leave admission
			// racing the driver goroutine.
			if hasRetirementBlocker(c.Snapshot().Blockers, "delegate") {
				t.Fatal("driver done published with the handoff lease still held")
			}
			after, err = tree.store.Load()
			if err != nil || !slices.ContainsFunc(after, func(e delegatestore.Event) bool {
				return e.SubtreeStopCompleted != nil && e.SubtreeStopCompleted.RequestSeq == stop.requestSeq
			}) {
				t.Fatalf("original driver stop did not settle: %v", err)
			}
			if _, err := root.ProcessInput(context.Background(), "consume-stop-driver-sentinel", nil); err != nil {
				t.Fatal(err)
			}
			claim, state, err = retirementClaimAfterFirstTurn(root, c)
			if err != nil || claim == nil {
				t.Fatalf("settled driver blocks: %+v %v", state, err)
			}
			defer c.Abort(claim, "")

		})
	}
}

// TestRetirementDelegateStopDriverPublishSerializesHandoff pins the lock order
// of the stop-driver handoff. The driver must release its handoff lease inside
// the owner lock whose scan the retirement evidence read takes, and publish done
// in the same critical section: a claim then either meets the lease and is
// refused before admission closes, or observes done closed and the lease gone.
// Releasing outside that lock let a claim enter preparing against a pending
// driver that would refuse it, closing input admission for a refusal.
func TestRetirementDelegateStopDriverPublishSerializesHandoff(t *testing.T) {
	t.Parallel()
	root, tree, _ := newRetirementDelegateController(t)
	defer root.Close()
	stop := &delegateStopState{done: make(chan struct{})}
	close(stop.done) // the drain returns at once; this test is about publication
	driver := newDelegateStopDriver()
	handoff, err := tree.beginRetirementMutation()
	if err != nil {
		t.Fatal(err)
	}
	var released, releasedAfterDone, releasedOutsideLock bool
	release := func() {
		released = true
		select {
		case <-driver.done:
			releasedAfterDone = true
		default:
		}
		if tree.mu.TryLock() {
			releasedOutsideLock = true
			tree.mu.Unlock()
		}
		handoff()
	}
	tree.runStopReconcileDriver(stop, driver, nil, release)
	retirementAwait(t, driver.done)
	if !released {
		t.Fatal("driver published done without releasing its handoff lease")
	}
	if releasedAfterDone {
		t.Error("handoff lease released after done was published")
	}
	if releasedOutsideLock {
		t.Error("handoff lease released outside the owner lock the retirement evidence scan takes")
	}
	if driver.err != nil {
		t.Fatal(driver.err)
	}
}

func TestRetirementDelegateTerminalCloseHandoff(t *testing.T) {
	t.Parallel()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	d := retirementIdleDelegate(t, root)
	child := tree.residentDelegateRuntime(d.DelegateID)
	finish := retirementPauseFileRead(t, transcriptPath(root.stateDir, d.ChildSessionID), func() error { return tree.Close(context.Background()) })
	defer finish()
	tree.mu.Lock()
	stop, closing := tree.stop, tree.closing
	tree.mu.Unlock()
	if stop == nil || !closing {
		t.Fatal("filesystem boundary was not reached inside original terminal Close")
	}
	before, err := tree.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	claim, state, err := c.TryClaim(true)
	if err != nil || claim != nil {
		t.Fatalf("paused terminal Close admitted retirement: %+v %v", state, err)
	}
	after, err := tree.store.Load()
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("retirement changed original terminal stop records: %v", err)
	}
	finish()
	if _, err := tree.store.Load(); err == nil {
		t.Fatal("terminal Close left store open")
	}
	tree.mu.Lock()
	terminal := tree.closing && tree.stop == nil && !tree.durable[d.DelegateID].CurrentRunOpen && tree.durable[d.DelegateID].PendingStopSeq == 0
	tree.mu.Unlock()
	child.mu.Lock()
	childClosed := child.state == SessionClosed
	child.mu.Unlock()
	if !terminal || !childClosed {
		t.Fatal("Close lost original terminal lifecycle semantics")
	}
}

func TestRetirementDelegateReconcileReturnedOwner(t *testing.T) {
	t.Parallel()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	d := retirementIdleDelegate(t, root)
	result, cancel, initial, err := tree.StopSubtree(rootDelegateActor(root.ID()), d.DelegateID)
	if err != nil {
		t.Fatal(err)
	}
	stop := tree.stopForResult(result)
	if stop == nil {
		t.Fatal("real stop owner missing")
	}
	executeDelegateCancelPlan(cancel)
	if err := root.executeDelegateMutationPlans(initial); err != nil {
		t.Fatal(err)
	}
	var retained delegateMutationPlans
	for !delegateStopDone(stop) {
		evidence, err := collectDelegateReconcileEvidence(tree.stateDir, tree.ReconcileRequirements())
		if err != nil {
			t.Fatal(err)
		}
		plans, err := tree.Reconcile(evidence)
		if err != nil {
			t.Fatal(err)
		}
		if delegateStopDone(stop) {
			retained = plans
			break
		}
		if err := root.executeDelegateMutationPlans(plans); err != nil {
			t.Fatal(err)
		}
	}
	if retained.retirementRelease == nil || len(retained.updates) == 0 {
		t.Fatal("final direct reconciliation did not return owned effects")
	}
	before, err := tree.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(before, func(e delegatestore.Event) bool {
		return e.SubtreeStopCompleted != nil && e.SubtreeStopCompleted.RequestSeq == stop.requestSeq
	}) {
		t.Fatal("original stop completion missing")
	}
	claim, state, err := c.TryClaim(true)
	if claim != nil {
		c.Abort(claim, "")
	}
	if err != nil || claim != nil {
		t.Errorf("retained reconciliation admitted retirement: %+v %v", state, err)
	}
	if err := root.executeDelegateMutationPlans(retained); err != nil {
		t.Fatal(err)
	}
	after, err := tree.store.Load()
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("consumer changed original reconciliation events: %v", err)
	}
	claim, state, err = c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("settled reconciliation blocks: %+v %v", state, err)
	}
	c.Abort(claim, "")
}

func TestRetirementDelegateStopAdmittedFirst(t *testing.T) {
	t.Parallel()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	d := retirementIdleDelegate(t, root)
	result, cancel, plans, err := tree.StopSubtree(rootDelegateActor(root.ID()), d.DelegateID)
	if err != nil {
		t.Fatal(err)
	}
	stop := tree.stopForResult(result)
	if stop == nil {
		t.Fatal("admitted stop has no original owner")
	}
	claim, state, err := c.TryClaim(true)
	if err != nil || claim != nil {
		t.Fatalf("pending stop admitted retirement: %+v %v", state, err)
	}
	executeDelegateCancelPlan(cancel)
	if err := root.executeDelegateMutationPlans(plans); err != nil {
		t.Fatal(err)
	}
	ctx, finish := context.WithTimeout(context.Background(), 10*time.Second)
	defer finish()
	if err := tree.drainStop(ctx, stop, root); err != nil {
		t.Fatal(err)
	}
	events, err := tree.store.Load()
	if err != nil || !slices.ContainsFunc(events, func(event delegatestore.Event) bool { return event.SubtreeStopCompleted != nil }) {
		t.Fatalf("original stop was not durably completed: %v", err)
	}
	claim, state, err = c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("settled stop blocks: %+v %v", state, err)
	}
	c.Abort(claim, "")
}
