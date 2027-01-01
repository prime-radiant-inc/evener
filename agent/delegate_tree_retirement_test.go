package agent

import (
	"bytes"
	"context"
	"errors"
	"os"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/model"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm/registry"
)

func TestRetirementColdDelegatePendingOutcomeBlocks(t *testing.T) {
	t.Parallel()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	seedDelegateReclaimRuntime(t, tree, "cold-pending", "", time.Unix(1, 0), false, false)
	tree.mu.Lock()
	tree.live["cold-pending"].runtime = nil
	tree.mu.Unlock()
	claim, state, err := c.TryClaim(true)
	if err != nil {
		t.Fatal(err)
	}
	if claim != nil {
		defer c.Abort(claim, "")
		t.Fatal("cold pointer concealed pending durable outcome")
	}
	if !slices.ContainsFunc(state.Blockers, func(b RetirementBlocker) bool {
		return b.Category == "delegate" && b.DelegateID == "cold-pending"
	}) {
		t.Fatalf("missing cold delegate blocker: %+v", state)
	}
}

func TestRetirementDelegateCreateClaimFirst(t *testing.T) {
	t.Parallel()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	claim, state, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("claim = %v state = %+v err = %v", claim, state, err)
	}
	defer c.Abort(claim, "")
	result := root.createDelegate(context.Background(), delegateArgs{Task: "retirement-create-sentinel"})
	if !errors.Is(result.Err, ErrRetirementUnavailable) {
		t.Errorf("create after claim error = %v, want ErrRetirementUnavailable", result.Err)
	}
	tree.mu.Lock()
	durable, reserved := len(tree.durable), len(tree.reservations)
	tree.mu.Unlock()
	if durable != 0 || reserved != 0 {
		t.Errorf("refused create left durable=%d reserved=%d, want no child identity or reservation", durable, reserved)
	}
}

func TestRetirementDelegateReservationClaimFirst(t *testing.T) {
	t.Parallel()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	claim, _, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("claim: %v %v", claim, err)
	}
	defer c.Abort(claim, "")
	reservation, err := tree.ReserveCreate(rootDelegateActor(root.ID()), delegateControllerCreatedEvent("unused", "").Created.Descriptor)
	if reservation != nil {
		defer tree.AbortStart(reservation)
	}
	if !errors.Is(err, ErrRetirementUnavailable) || reservation != nil {
		t.Fatalf("ReserveCreate after claim = %v, %v; want refusal before reservation", reservation, err)
	}
}

func TestRetirementDelegateCloseClaimFirst(t *testing.T) {
	t.Parallel()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	before, err := tree.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	claim, _, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("claim: %v %v", claim, err)
	}
	defer c.Abort(claim, "")
	if err := tree.Close(context.Background()); !errors.Is(err, ErrRetirementUnavailable) {
		t.Errorf("Close after claim = %v, want retirement refusal", err)
	}
	after, err := tree.store.Load()
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Errorf("original store changed/closed: %v", err)
	}
	tree.mu.Lock()
	closing, stop := tree.closing, tree.stop
	tree.mu.Unlock()
	if closing || stop != nil {
		t.Errorf("refused Close published closing=%v stop=%v", closing, stop)
	}
}

func TestRetirementDelegateCreatedChildInheritsController(t *testing.T) {
	t.Parallel()
	root, _, c := newRetirementDelegateController(t)
	defer root.Close()
	result := root.createDelegate(context.Background(), delegateArgs{Task: "inherit-controller-sentinel"})
	if result.Err != nil {
		t.Fatal(result.Err)
	}
	children := root.subagents.sessions()
	if len(children) != 1 {
		t.Fatalf("children = %d", len(children))
	}
	if got := children[0].retirementController.Load(); got != c {
		t.Fatalf("child inherited %p, want exact process controller %p", got, c)
	}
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

func TestRetirementDelegateRealIdleSource(t *testing.T) {
	t.Parallel()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	result := retirementIdleDelegate(t, root)
	claim, state, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("real idle delegate %s not eligible: %+v %v", result.DelegateID, state, err)
	}
	defer c.Abort(claim, "")
	tree.mu.Lock()
	fence := tree.retirementClaim
	tree.mu.Unlock()
	if fence != claim {
		t.Fatal("tree fence is not exact outer claim")
	}
}

func TestRetirementAfterSharedLaneRemoval(t *testing.T) {
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	d := retirementIdleDelegate(t, root)
	child := tree.residentDelegateRuntime(d.DelegateID)
	if err := root.retireRetainedSharedChild(t.Context(), child.currentEnv().WorkingDirectory(), d.ChildSessionID); err != nil {
		t.Fatal(err)
	}
	f := retirementPreservationFixture{t: t, root: root, controller: c}
	f.retire()
}

func TestRetirementAfterWatchedDelegateRelease(t *testing.T) {
	f := newReleasedWatchFixture(t, "", true)
	c := retirementEvidenceController(t, f.root)
	f.root.client.Register(&retirementDelegateAdapter{name: "openai"})
	if _, err := f.root.ProcessInput(t.Context(), "settle", nil); err != nil {
		t.Fatal(err)
	}
	joinRetirementTreeEmitters(f.root)
	assertRetirementEvidenceBlocked(t, c, "watch")
	if !f.runtime.releaseIdleRuntimeAfterFinalize() {
		t.Fatal("idle release refused the settled watched delegate")
	}
	owner := retirementPreservationFixture{t: t, root: f.root, controller: c}
	owner.retire()
}

// TestRetirementAfterIdleReleaseCoversReleasedMember: whole-tree retirement
// must claim and commit over a member whose runtime the idle release already
// released — production's shape after the grace period, which the fixtures
// that keep children warm otherwise hide. The released member must not block
// the claim, must keep its durable identity, and must not be torn down a
// second time.
func TestRetirementAfterIdleReleaseCoversReleasedMember(t *testing.T) {
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	result := retirementIdleDelegate(t, root)
	tree.mu.Lock()
	live := tree.live[result.DelegateID]
	tree.mu.Unlock()
	if live == nil || live.runtime == nil {
		t.Fatal("fixture delegate is not resident before the idle release")
	}
	runtime := live.runtime
	if !runtime.releaseIdleRuntimeAfterFinalize() {
		t.Fatal("idle release refused the terminal fixture delegate")
	}

	claim, state, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("whole-tree retirement refused over a released member: %+v %v", state, err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = c.Abort(claim, "")
		}
	}()
	if err := c.Commit(claim); err != nil {
		t.Fatalf("commit whole-tree retirement over a released member: %v", err)
	}
	committed = true

	tree.mu.Lock()
	aggregate := tree.durable[result.DelegateID]
	tree.mu.Unlock()
	if aggregate == nil {
		t.Fatal("released member lost its durable identity at retirement")
	}
	// The idle release already spent this runtime's one teardown pass;
	// retirement over the released member must not have needed another.
	if err := runtime.releaseRuntime(context.Background(), closeOptions{}, releaseRetirement); !errors.Is(err, errRetirementTeardownSpent) {
		t.Fatalf("released runtime teardown pass after retirement: err = %v, want errRetirementTeardownSpent", err)
	}
}

func TestRetirementDelegateIdleEntrypointsClaimFirst(t *testing.T) {
	t.Parallel()
	for name, enter := range map[string]func(*Session, *delegateTreeController, delegateResult) error{
		"attention open": func(_ *Session, tree *delegateTreeController, d delegateResult) error {
			_, err := tree.openDelegateAttention(d.DelegateID, "original-attention-sentinel")
			return err
		},
		"idle attach": func(root *Session, tree *delegateTreeController, d delegateResult) error {
			installation, err := tree.beginIdleRuntimeInstallation(d.DelegateID)
			if err != nil {
				return err
			}
			defer installation.release()
			return installation.attach(root.subagents.get(d.ChildSessionID).sess)
		},
		"shell registration": func(_ *Session, tree *delegateTreeController, d delegateResult) error {
			tree.mu.Lock()
			generation := tree.durable[d.DelegateID].Generation
			before := len(tree.work)
			tree.mu.Unlock()
			_, err := tree.BeginShellWork(delegateLease{delegateID: d.DelegateID, generation: generation})
			tree.mu.Lock()
			after := len(tree.work)
			tree.mu.Unlock()
			if before != after {
				t.Error("refused shell registration allocated work")
			}
			return err
		},
		"reconcile": func(_ *Session, tree *delegateTreeController, _ delegateResult) error {
			plans, err := tree.Reconcile(emptyDelegateReconcileEvidence(tree))
			if plans.retirementRelease != nil {
				defer plans.retirementRelease()
			}
			return err
		},
		"steering": func(root *Session, tree *delegateTreeController, d delegateResult) error {
			_, err := tree.BeginSteerPersistence(rootDelegateActor(root.ID()), d.DelegateID)
			return err
		},
		"attention reservation": func(root *Session, tree *delegateTreeController, d delegateResult) error {
			r, err := tree.ReserveAttention(root.subagents.get(d.ChildSessionID).sess, "attention-sentinel")
			if r != nil {
				defer tree.AbortStart(r)
			}
			return err
		},
		"send": func(root *Session, _ *delegateTreeController, d delegateResult) error {
			return (delegateRuntime{owner: root}).send(context.Background(), d.DelegateID, "send-sentinel", 0).result.Err
		},
		"cold reconstruct": func(root *Session, _ *delegateTreeController, d delegateResult) error {
			_, _, err := root.restoreColdDelegateAttentionRuntime(d.DelegateID)
			return err
		},
		"reserve start": func(root *Session, tree *delegateTreeController, d delegateResult) error {
			r, err := tree.ReserveStart(rootDelegateActor(root.ID()), d.DelegateID)
			if r != nil {
				defer tree.AbortStart(r)
			}
			return err
		},
		"stop": func(root *Session, tree *delegateTreeController, d delegateResult) error {
			_, _, _, err := tree.StopSubtree(rootDelegateActor(root.ID()), d.DelegateID)
			return err
		},
		"stop driver": func(root *Session, tree *delegateTreeController, d delegateResult) error {
			_, _, _, err := tree.StopSubtreeAndDrive(context.Background(), rootDelegateActor(root.ID()), d.DelegateID)
			return err
		},
		"close resumability": func(root *Session, tree *delegateTreeController, d delegateResult) error {
			_, err := tree.CloseResumability(rootDelegateActor(root.ID()), d.DelegateID, "test-stop")
			return err
		},
		"capacity reclaim": func(_ *Session, tree *delegateTreeController, _ delegateResult) error {
			claim, err := tree.ClaimRuntimeReclamation(1)
			if claim != nil {
				defer tree.AbortRuntimeReclamation(claim)
			}
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			root, tree, c := newRetirementDelegateController(t)
			defer root.Close()
			d := retirementIdleDelegate(t, root)
			before, err := tree.store.Load()
			if err != nil {
				t.Fatal(err)
			}
			claim, state, err := c.TryClaim(true)
			if err != nil || claim == nil {
				t.Fatalf("claim: %+v %v", state, err)
			}
			defer c.Abort(claim, "")
			if err := enter(root, tree, d); !errors.Is(err, ErrRetirementUnavailable) {
				t.Errorf("entry after claim = %v, want retirement refusal", err)
			}
			after, err := tree.store.Load()
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Errorf("refused entry changed original durable records: %v", err)
			}
		})
	}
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
	barrierModel := root.currentProfile().Model()
	if beforeReservation {
		// A different catalog model lists during selection; the same model takes
		// the selection fast path and first lists during child initialization.
		barrierModel = "gpt-4.1-nano"
	}
	var listing sync.Once
	adapter := &retirementDelegateAdapter{name: "openai", liveModels: func(context.Context) ([]registry.Model, error) {
		listing.Do(func() { close(entered); <-resume })
		return listedModels(barrierModel), nil
	}}
	root.client = registryClient(t, map[string]registry.Provider{
		"openai": {Base: "openai", APIKey: "fixture-key", Models: modelRows(root.currentProfile().Model(), "gpt-4.1-nano")},
	}, adapter)
	if _, reason := model.ResolvePluginAgentRef(root.client.Registry(), root.currentProfile(), barrierModel); reason != "" {
		t.Fatalf("barrier model is not selectable: %s", reason)
	}
	root.pluginAgents["retirement-list"] = plugin.Agent{Model: barrierModel}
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
