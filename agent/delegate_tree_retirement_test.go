package agent

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"testing"
)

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

func TestRetirementDelegateStaleClaimCannotClearTreeFence(t *testing.T) {
	t.Parallel()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	retirementIdleDelegate(t, root)
	first, _, err := c.TryClaim(true)
	if err != nil || first == nil {
		t.Fatalf("first claim: %v", err)
	}
	if err := c.Abort(first, ""); err != nil {
		t.Fatal(err)
	}
	second, _, err := c.TryClaim(true)
	if err != nil || second == nil {
		t.Fatalf("second claim: %v", err)
	}
	defer c.Abort(second, "")
	tree.clearRetirementFence(first)
	if err := c.Abort(first, ""); !errors.Is(err, ErrRetirementUnavailable) {
		t.Fatalf("stale abort: %v", err)
	}
	tree.mu.Lock()
	exact := tree.retirementClaim == second
	tree.mu.Unlock()
	if !exact {
		t.Fatal("stale claim cleared current tree fence")
	}
}

func TestRetirementDelegateReleaseExactRuntime(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"no fence", "exact", "replacement"} {
		t.Run(mode, func(t *testing.T) {
			root, tree, c := newRetirementDelegateController(t)
			defer root.Close()
			d := retirementIdleDelegate(t, root)
			original := tree.residentDelegateRuntime(d.DelegateID)
			provided := original
			if mode == "replacement" {
				if err := root.reclaimDelegateRuntimeCapacity(tree.maxRetainedTerminal); err != nil {
					t.Fatal(err)
				}
				_, sub, err := root.restoreColdDelegateAttentionRuntime(d.DelegateID)
				if err != nil {
					t.Fatal(err)
				}
				original = sub.sess
				if original == provided {
					t.Fatal("real reconstruction did not replace pointer")
				}
			}
			before, err := tree.store.Load()
			if err != nil {
				t.Fatal(err)
			}
			if mode != "no fence" {
				claim, state, err := c.TryClaim(true)
				if err != nil || claim == nil {
					t.Fatalf("claim: %+v %v", state, err)
				}
				defer c.Abort(claim, "")
			}
			durableBefore := retirementDelegateDurableState(t, tree)
			tree.releaseRetiredRuntimes(map[string]*Session{d.DelegateID: provided})
			want := original
			if mode == "exact" {
				want = nil
			}
			if tree.residentDelegateRuntime(d.DelegateID) != want {
				t.Fatal("release did not preserve exact pointer contract")
			}
			if !bytes.Equal(durableBefore, retirementDelegateDurableState(t, tree)) {
				t.Fatal("nonterminal pointer release changed original durable state")
			}
			after, err := tree.store.Load()
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatalf("nonterminal pointer release changed durable events: %v", err)
			}
		})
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
