package agent

import (
	"bytes"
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
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm/registry"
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
	d := retirementColdIdleDelegate(t, root, tree)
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
func TestRetirementDelegateWatchReceiptOrders(t *testing.T) {
	t.Parallel()
	t.Run("claim first", func(t *testing.T) {
		root, tree, c := newRetirementDelegateController(t)
		defer root.Close()
		claim, _, err := c.TryClaim(true)
		if err != nil || claim == nil {
			t.Fatalf("claim: %v %v", claim, err)
		}
		defer c.Abort(claim, "")
		for _, acquire := range []func() (*delegateWatchReceipt, error){
			func() (*delegateWatchReceipt, error) {
				return tree.BeginWatchEnqueue("", 0, "", "receipt-sentinel", 1, false)
			},
			func() (*delegateWatchReceipt, error) {
				return tree.AcquireWatchDelivery("", 0, "", "receipt-sentinel", 1, false)
			},
		} {
			receipt, err := acquire()
			if !errors.Is(err, ErrRetirementUnavailable) || receipt != nil {
				t.Errorf("watch admitted behind claim: %+v %v", receipt, err)
			}
		}
		tree.mu.Lock()
		published := len(tree.watchEnqueues) + len(tree.watchDeliveries)
		tree.mu.Unlock()
		if published != 0 {
			t.Errorf("refusal published %d original receipts", published)
		}
	})
	t.Run("receipt first retains exact settlement authority", func(t *testing.T) {
		root, tree, c := newRetirementDelegateController(t)
		defer root.Close()
		receipt, err := tree.BeginWatchEnqueue("", 0, "", "receipt-sentinel", 7, false)
		if err != nil {
			t.Fatal(err)
		}
		claim, state, err := c.TryClaim(true)
		if err != nil || claim != nil {
			t.Fatalf("pending enqueue admitted retirement: %v %+v %v", claim, state, err)
		}
		tree.mu.Lock()
		original := tree.watchEnqueues[receipt.token]
		tree.mu.Unlock()
		if original != receipt || original.deliveryID != "receipt-sentinel" || original.updateSeq != 7 {
			t.Fatal("claim attempt erased or replaced original receipt")
		}
		delivery, err := tree.CompleteWatchEnqueue(receipt)
		if err != nil {
			t.Fatal(err)
		}
		if delivery.deliveryID != receipt.deliveryID || delivery.updateSeq != receipt.updateSeq || delivery.sourceGeneration != receipt.sourceGeneration || delivery.token == receipt.token {
			t.Fatal("settlement lost receipt identity")
		}
		claim, _, err = c.TryClaim(true)
		if err != nil || claim != nil {
			t.Fatalf("pending delivery admitted retirement: %v %v", claim, err)
		}
		if err := tree.CompleteWatchDelivery(delivery); err != nil {
			t.Fatal(err)
		}
		claim, state, err = c.TryClaim(true)
		if err != nil || claim == nil {
			t.Fatalf("settled receipt blocks retirement: %+v %v", state, err)
		}
		if err := c.Abort(claim, ""); err != nil {
			t.Fatal(err)
		}
	})
}

// retirementCreateBarrierTripwire bounds the two waits in
// retirementCreateListingBarrier: the create reaching the model-list barrier, and
// the create finishing after the barrier is released. Neither is the fixture's
// rendezvous — `entered` is, since it closes while the create is parked inside its
// first model listing. Reaching that listing runs the create's selection and, in
// the after-reservation case, the committed reservation's durable writes and the
// child Session's construction up to its own startup listing; after the release
// the create still finishes that construction, installs and adopts the child
// Session, preseedes the transcript, completes the committed start durably, and
// launches. No channel this fixture controls gates any of that, and no production
// deadline bounds it either (the committed start's context is
// context.WithCancel(context.Background()), #4133), so both ceilings are hang
// guards, never speed assertions, and must sit far above what the work costs at
// rest.
//
// 30s matches this package's standing whole-operation tripwire for in-process
// work (stallHandshakeTimeout, awaitSignal); a correct create
// reaches and leaves the barrier in tens of milliseconds at rest, so nothing but
// a genuine hang reaches this. The previous 10s was sized as if both waits were
// the rendezvous they follow, and #4133's evidence shows it was not: a controlled
// 12s pause on one legitimate post-barrier step
// (testOnly.delegateInitialInputAppend inside preseedInput) made the 10s guard
// fire with the create healthy, and in the field sighting the post-release fatal
// came after the reach wait had already spent ~8.9s of the test's 18.86s.
const retirementCreateBarrierTripwire = 30 * time.Second

func TestRetirementDelegateCreateBeforeReservation(t *testing.T) {
	t.Parallel()
	retirementCreateListingBarrier(t, true)
}

func TestRetirementDelegateCreateAfterReservationBeforeInstall(t *testing.T) {
	t.Parallel()
	retirementCreateListingBarrier(t, false)
}

func retirementCreateListingBarrier(t *testing.T, beforeReservation bool) {
	t.Helper()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	entered, resume := make(chan struct{}), make(chan struct{})
	var release sync.Once
	defer release.Do(func() { close(resume) })
	model := root.currentProfile().Model()
	if beforeReservation {
		// A different catalog model lists during selection; the same model takes
		// the selection fast path and first lists during child initialization.
		model = "gpt-4.1-nano"
	}
	var listing sync.Once
	adapter := &retirementDelegateAdapter{name: "openai", liveModels: func(context.Context) ([]registry.Model, error) {
		listing.Do(func() { close(entered); <-resume })
		return listedModels(model), nil
	}}
	root.client = registryClient(t, map[string]registry.Provider{
		"openai": {Base: "openai", APIKey: "fixture-key", Models: modelRows(root.currentProfile().Model(), "gpt-4.1-nano")},
	}, adapter)
	if _, reason := resolvePluginAgentRef(root.client.Registry(), root.currentProfile(), model); reason != "" {
		t.Fatalf("barrier model is not selectable: %s", reason)
	}
	root.pluginAgents["retirement-list"] = plugin.Agent{Model: model}
	result := make(chan delegateResult, 1)
	go func() {
		result <- root.createDelegate(context.Background(), delegateArgs{Task: "before-reservation-sentinel", AgentType: "retirement-list"})
	}()
	// Not the rendezvous: in the after-reservation case this spans the committed
	// reservation's durable writes (see retirementCreateBarrierTripwire).
	select {
	case <-entered:
	case <-time.After(retirementCreateBarrierTripwire):
		t.Fatal("external dependency barrier was not reached")
	}
	tree.mu.Lock()
	unpublished := len(tree.durable) == 0 && len(tree.reservations) == 0
	committedWithoutRuntime := len(tree.durable) == 1
	for _, live := range tree.live {
		committedWithoutRuntime = committedWithoutRuntime && live.binding != nil && live.runtime == nil
	}
	tree.mu.Unlock()
	if beforeReservation && !unpublished {
		t.Fatal("model-list barrier was not before reservation")
	}
	if !beforeReservation && !committedWithoutRuntime {
		t.Fatal("model-list barrier was not after committed reservation before runtime install")
	}
	claim, state, err := c.TryClaim(true)
	if err != nil || claim != nil {
		t.Fatalf("pre-reservation create admitted retirement: %+v %v", state, err)
	}
	release.Do(func() { close(resume) })
	var d delegateResult
	select {
	case d = <-result:
	// Awaits the create's own result; the bound is only a hang guard over the
	// rest of the create (see retirementCreateBarrierTripwire).
	case <-time.After(retirementCreateBarrierTripwire):
		t.Fatal("create did not leave model-list barrier")
	}
	if d.Err != nil {
		t.Fatal(d.Err)
	}
	retirementSettleDelegate(t, root, d)
	tree.mu.Lock()
	count := len(tree.durable)
	original := tree.durable[d.DelegateID]
	tree.mu.Unlock()
	if count != 1 || original == nil || original.Descriptor.ChildSessionID != d.ChildSessionID {
		t.Fatal("create duplicated or replaced child identity")
	}
	claim, state, err = c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("settled create blocks: %+v %v", state, err)
	}
	c.Abort(claim, "")
}

func TestRetirementDelegateDescendantSendAdmittedFirst(t *testing.T) {
	t.Parallel()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	d := retirementIdleDelegate(t, root)
	original := tree.residentDelegateRuntime(d.DelegateID)
	tree.mu.Lock()
	generation := tree.durable[d.DelegateID].Generation
	tree.mu.Unlock()
	adapter := &retirementModelBarrier{name: "openai", sessionID: d.ChildSessionID, entered: make(chan struct{}), resume: make(chan struct{})}
	var release sync.Once
	defer release.Do(func() { close(adapter.resume) })
	root.client.Register(adapter)
	result := (delegateRuntime{owner: root}).send(context.Background(), d.DelegateID, "descendant-send-sentinel", 0).result
	if result.Err != nil {
		t.Fatal(result.Err)
	}
	retirementAwait(t, adapter.entered)
	transcriptPath := schema.SessionTranscriptPath(root.stateDir, d.ChildSessionID)
	originalInput, err := os.ReadFile(transcriptPath)
	if err != nil || bytes.Count(originalInput, []byte("descendant-send-sentinel")) != 1 {
		t.Fatalf("original send input was not persisted exactly once: %v", err)
	}
	claim, state, err := c.TryClaim(true)
	if err != nil || claim != nil {
		t.Fatalf("descendant-only send admitted retirement: %+v %v", state, err)
	}
	preservedInput, err := os.ReadFile(transcriptPath)
	if err != nil || !bytes.Equal(originalInput, preservedInput) {
		t.Fatalf("retirement attempt changed original populated send transcript: %v", err)
	}
	if tree.residentDelegateRuntime(d.DelegateID) != original || original.retirementController.Load() != c {
		t.Fatal("send replaced runtime or lost inherited controller")
	}
	tree.mu.Lock()
	current := tree.durable[d.DelegateID].Generation
	count := len(tree.durable)
	tree.mu.Unlock()
	if current != generation+1 || count != 1 {
		t.Fatalf("send generation %d (previous %d), members %d", current, generation, count)
	}
	work, err := tree.BeginShellWork(delegateLease{delegateID: d.DelegateID, generation: current})
	if err != nil {
		t.Fatal(err)
	}
	claim, state, err = c.TryClaim(true)
	if err != nil || claim != nil {
		t.Fatalf("owned shell work admitted retirement: %+v %v", state, err)
	}
	if err := tree.AbortShellWork(work); err != nil {
		t.Fatal(err)
	}
	release.Do(func() { close(adapter.resume) })
	retirementSettleDelegate(t, root, d)
	claim, state, err = c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("settled descendant send blocks: %+v %v", state, err)
	}
	c.Abort(claim, "")
}

// retirementColdReconstructionTripwire bounds the two concurrent cold-restore
// goroutines' completion in TestRetirementDelegateColdReconstructionAdmittedFirst.
// The fixture's rendezvous is `entered`: it closes while the original manager's
// claim is still parked inside its first model listing. After `resume`, the
// restore still constructs the child Session, installs it and adopts it, none
// of which is gated by a fixture channel or bounded by a production deadline;
// the old 10s was sized as if the wait were the rendezvous it follows. A
// correct restore finishes in well under a second at rest, so 30s is a hang
// guard and matches this package's standing whole-operation tripwire for
// in-process work (stallHandshakeTimeout, retirementCreateBarrierTripwire,
// retirementColdClaimTripwire, stalledRefreshTripwire).
const retirementColdReconstructionTripwire = 30 * time.Second

func TestRetirementDelegateColdReconstructionAdmittedFirst(t *testing.T) {
	t.Parallel()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	d := retirementIdleDelegate(t, root)
	old := tree.residentDelegateRuntime(d.DelegateID)
	if err := root.reclaimDelegateRuntimeCapacity(tree.maxRetainedTerminal); err != nil {
		t.Fatal(err)
	}
	before, err := tree.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	entered, resume := make(chan struct{}), make(chan struct{})
	var listing, release sync.Once
	defer release.Do(func() { close(resume) })
	model := root.currentProfile().Model()
	adapter := &retirementDelegateAdapter{name: "openai", liveModels: func(context.Context) ([]registry.Model, error) {
		listing.Do(func() { close(entered); <-resume })
		return listedModels(model), nil
	}}
	root.client = registryClient(t, map[string]registry.Provider{"openai": {Base: "openai", APIKey: "fixture-key", Models: modelRows(model)}}, adapter)
	type restored struct {
		sub *subagent
		err error
	}
	done := make(chan restored, 2)
	for range 2 {
		go func() {
			_, sub, err := root.restoreColdDelegateAttentionRuntime(d.DelegateID)
			done <- restored{sub, err}
		}()
	}
	retirementAwait(t, entered)
	root.subagents.mu.Lock()
	pending := root.subagents.children.PendingCount()
	root.subagents.mu.Unlock()
	if pending != 1 || tree.residentDelegateRuntime(d.DelegateID) != nil {
		t.Fatal("cold reconstruction did not retain one original manager claim before install")
	}
	claim, state, err := c.TryClaim(true)
	if err != nil || claim != nil {
		t.Fatalf("cold reconstruction admitted retirement: %+v %v", state, err)
	}
	release.Do(func() { close(resume) })
	var exact *Session
	for range 2 {
		select {
		case got := <-done:
			if got.err != nil || got.sub == nil || got.sub.sess == nil {
				t.Fatalf("restore: %+v", got)
			}
			if exact == nil {
				exact = got.sub.sess
			} else if exact != got.sub.sess {
				t.Fatal("concurrent restore duplicated runtime")
			}
		case <-time.After(retirementColdReconstructionTripwire):
			t.Fatal("cold reconstruction did not finish")
		}
	}
	if exact == old || exact.ID() != d.ChildSessionID || exact.retirementController.Load() != c || tree.residentDelegateRuntime(d.DelegateID) != exact {
		t.Fatal("cold reconstruction lost exact saved identity or inherited controller")
	}
	after, err := tree.store.Load()
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("idle reconstruction changed original durable delegate records: %v", err)
	}
	claim, state, err = c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("settled reconstruction blocks: %+v %v", state, err)
	}
	c.Abort(claim, "")
}
func TestRetirementDelegateAttentionSourceRefusal(t *testing.T) {
	t.Parallel()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	cold := retirementColdIdleDelegate(t, root, tree)
	d := retirementIdleDelegate(t, root)
	sub := root.subagents.get(d.ChildSessionID)
	const attentionID = "attention-original-sentinel"
	if _, err := sub.sess.appendDelegateNotificationDurably(attentionID, "attention-content-sentinel"); err != nil {
		t.Fatal(err)
	}
	if _, err := tree.openDelegateAttention(d.DelegateID, attentionID); err != nil {
		t.Fatal(err)
	}
	before, err := tree.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	path := transcriptPath(root.stateDir, d.ChildSessionID)
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	tree.mu.Lock()
	generation := tree.durable[d.DelegateID].Generation
	_, pending := attentionWakeIDsOf(tree, d.DelegateID)[attentionID]
	tree.mu.Unlock()
	if !pending {
		t.Fatal("original attention source was not populated")
	}
	finish := retirementPauseColdClaim(t, c, schema.SessionMetaPath(root.stateDir, cold.ChildSessionID))
	defer finish()
	added, blocker, _, emit, err := tree.tryOpenDelegateAttention(d.DelegateID, attentionID)
	if !errors.Is(err, ErrRetirementUnavailable) || added || blocker != nil || emit {
		t.Fatalf("populated attention entry not refused: added=%v emit=%v %v", added, emit, err)
	}
	tree.mu.Lock()
	_, pending = attentionWakeIDsOf(tree, d.DelegateID)[attentionID]
	exact := tree.durable[d.DelegateID].Generation == generation
	tree.mu.Unlock()
	if !pending || !exact {
		t.Fatal("refusal lost original attention source/generation")
	}
	after, err := tree.store.Load()
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("refusal changed original attention events: %v", err)
	}
	preserved, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(original, preserved) {
		t.Fatalf("refusal changed original attention transcript: %v", err)
	}
	finish()
	if !root.driveDelegateAttention(sub) {
		t.Fatal("real attention owner did not accept original source")
	}
	retirementSettleDelegate(t, root, d)
	if rows := pendingAttentionRowsForTest(t, tree, d.DelegateID); len(rows) != 0 {
		t.Fatalf("original attention was not settled: rows=%#v", rows)
	}
	tree.mu.Lock()
	current := tree.durable[d.DelegateID].Generation
	tree.mu.Unlock()
	if current != generation+1 {
		t.Fatalf("attention owner generation = %d, original=%d", current, generation)
	}
	claim, state, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("settled attention source blocks: %+v %v", state, err)
	}
	c.Abort(claim, "")
}

func TestRetirementDelegatePopulatedSourceRefusal(t *testing.T) {
	t.Parallel()
	for _, family := range []string{"outcome", "watch"} {
		t.Run(family, func(t *testing.T) {
			root, tree, c := newRetirementDelegateController(t)
			defer root.Close()
			d := retirementColdIdleDelegate(t, root, tree)
			var plans delegateMutationPlans
			var watch *delegateWatchReceipt
			if family == "outcome" {
				r, err := tree.ReserveStart(rootDelegateActor(root.ID()), d.DelegateID)
				if err != nil {
					t.Fatal(err)
				}
				started, err := tree.CommitStart(r)
				if err != nil {
					t.Fatal(err)
				}
				plans, err = tree.FailCommittedRestart(started.lease, delegatePermanentStartFailure(errors.New("original-outcome-sentinel"), "construction_failed"))
				if err != nil || len(plans.deliveries) != 1 {
					t.Fatalf("create pending outcome: %v %v", plans, err)
				}
			} else {
				var err error
				tree.mu.Lock()
				generation := tree.durable[d.DelegateID].Generation
				tree.mu.Unlock()
				watch, err = tree.BeginWatchEnqueue(d.DelegateID, generation, "", "original-watch-sentinel", 71, true)
				if err != nil {
					t.Fatal(err)
				}
			}
			before, err := tree.store.Load()
			if err != nil {
				t.Fatal(err)
			}
			finish := retirementPauseColdClaim(t, c, schema.SessionMetaPath(root.stateDir, d.ChildSessionID))
			defer finish()
			if family == "outcome" {
				plan := plans.deliveries[0]
				token, admitted, err := tree.BeginDelivery(plan)
				if !errors.Is(err, ErrRetirementUnavailable) || admitted || token != (delegateDeliveryToken{}) {
					t.Fatalf("refused source admission: %+v %v %v", token, admitted, err)
				}
				tree.mu.Lock()
				original := tree.deliveryClaims[plan.deliveryID]
				preserved := original != nil && original.token == plan.claim && original.delegateID == d.DelegateID
				tree.mu.Unlock()
				if !preserved {
					t.Fatal("refusal consumed original outcome claim identity")
				}
			} else {
				_, err := tree.AcquireWatchDelivery(watch.sourceDelegateID, watch.sourceGeneration, watch.receiverDelegateID, watch.deliveryID, watch.updateSeq, true)
				if !errors.Is(err, ErrRetirementUnavailable) {
					t.Fatalf("watch refusal: %v", err)
				}
				tree.mu.Lock()
				preserved := tree.watchEnqueues[watch.token] == watch && len(tree.watchDeliveries) == 0
				tree.mu.Unlock()
				if !preserved {
					t.Fatal("refusal consumed original watch receipt")
				}
			}
			after, err := tree.store.Load()
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatalf("refusal changed original durable source/generation: %v", err)
			}
			finish()
			if family == "outcome" {
				if err := root.executeDelegateMutationPlans(plans); err != nil {
					t.Fatal(err)
				}
				settled, err := tree.store.Load()
				if err != nil || !slices.ContainsFunc(settled, func(event delegatestore.Event) bool {
					return event.DelegateID == d.DelegateID && event.DeliveryAcknowledged != nil && event.DeliveryAcknowledged.DeliveryID == plans.deliveries[0].deliveryID
				}) {
					t.Fatalf("outcome settlement failed original delivery ack: %v", err)
				}
				if _, err := root.ProcessInput(context.Background(), "consume-original-outcome", nil); err != nil {
					t.Fatal(err)
				}
			} else {
				delivery, err := tree.CompleteWatchEnqueue(watch)
				if err != nil {
					t.Fatal(err)
				}
				if delivery.sourceGeneration != watch.sourceGeneration || delivery.deliveryID != watch.deliveryID || delivery.updateSeq != watch.updateSeq {
					t.Fatal("watch settlement lost original source identity")
				}
				if err := tree.CompleteWatchDelivery(delivery); err != nil {
					t.Fatal(err)
				}
			}
			claim, state, err := retirementClaimAfterFirstTurn(root, c)
			if err != nil || claim == nil {
				t.Fatalf("settled source blocks eligibility: %+v %v", state, err)
			}
			defer c.Abort(claim, "")
		})
	}
}

func TestRetirementDelegateIdleInstallationOwnerBoundary(t *testing.T) {
	t.Parallel()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	d := retirementColdIdleDelegate(t, root, tree)
	started, _, err := tree.idleDelegateRestoreCommit(d.DelegateID)
	if err != nil {
		t.Fatal(err)
	}
	runtime := delegateRuntime{owner: root}
	candidate, restored, finish, err := runtime.restoreIdleForSend(started)
	if err != nil {
		finish(nil, err)
		t.Fatal(err)
	}
	if !restored {
		finish(candidate, nil)
		t.Fatal("expected genuinely cold candidate")
	}
	defer finish(candidate, nil)
	// Exercise the real manager's atomic bind/publication contract, observing
	// callbacks within its bind rather than relying on racing a notification reader.
	installation, err := tree.beginIdleRuntimeInstallation(d.DelegateID)
	if err != nil {
		t.Fatal(err)
	}
	defer installation.release()
	install := func(selected *subagent) error { return installation.attach(selected.sess) }
	for len(c.changed) != 0 {
		<-c.changed
	}
	c.mu.Lock()
	before := c.nextLease
	c.mu.Unlock()
	tracked, inserted, err := root.subagents.admitReconstructed(candidate, func(selected *subagent) error {
		if root.subagents.mu.TryLock() {
			root.subagents.mu.Unlock()
			t.Error("bind lost atomic manager ownership")
		}
		err := install(selected)
		c.mu.Lock()
		after := c.nextLease
		c.mu.Unlock()
		if before != after {
			t.Error("idle installation acquired retirement admission under manager lock")
		}
		select {
		case <-c.changed:
			t.Error("idle installation notified retirement under manager lock")
		default:
		}
		return err
	})
	if err != nil || !inserted || tracked != candidate {
		t.Fatalf("install: inserted=%v tracked=%p candidate=%p err=%v", inserted, tracked, candidate, err)
	}
	if tree.residentDelegateRuntime(d.DelegateID) != candidate.sess {
		t.Fatal("manager publication lost exact bound runtime")
	}
}

func TestRetirementDelegateCloseResumabilityReturnedOwner(t *testing.T) {
	t.Parallel()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	d := retirementIdleDelegate(t, root)
	plans, err := tree.CloseResumability(rootDelegateActor(root.ID()), d.DelegateID, "closure-sentinel")
	if err != nil {
		t.Fatal(err)
	}
	if len(plans.updates) != 1 {
		t.Fatalf("closure updates: %d", len(plans.updates))
	}
	before, err := tree.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(before, func(e delegatestore.Event) bool {
		return e.DelegateID == d.DelegateID && e.ResumabilityClosed != nil && e.ResumabilityClosed.Reason == "closure-sentinel"
	}) {
		t.Fatal("original closure identity missing")
	}
	claim, state, err := c.TryClaim(true)
	if claim != nil {
		c.Abort(claim, "")
	}
	if err != nil || claim != nil {
		t.Errorf("unapplied closure effects admitted retirement: %+v %v", state, err)
	}
	if err := root.executeDelegateMutationPlans(plans); err != nil {
		t.Fatal(err)
	}
	after, err := tree.store.Load()
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("applying closure changed original events: %v", err)
	}
	claim, state, err = c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("applied closure blocks retirement: %+v %v", state, err)
	}
	c.Abort(claim, "")
}
