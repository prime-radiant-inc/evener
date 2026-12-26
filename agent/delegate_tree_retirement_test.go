package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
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
	// TRIPWIRE: completion is the runner's channel, never a timing guess. The
	// bound only prevents a broken fixture from hanging the package indefinitely.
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

func TestRetirementColdDelegateEvidence(t *testing.T) {
	t.Parallel()
	for _, fault := range []string{"healthy", "descriptor", "wrong transcript ref", "transcript", "corrupt transcript", "recovery", "reservation", "open run", "shell work"} {
		t.Run(fault, func(t *testing.T) {
			root, tree, c := newRetirementDelegateController(t)
			defer root.Close()
			d := retirementIdleDelegate(t, root)
			// Use the production capacity reclaimer, including actual child teardown.
			if err := root.reclaimDelegateRuntimeCapacity(tree.maxRetainedTerminal); err != nil {
				t.Fatal(err)
			}
			if tree.residentDelegateRuntime(d.DelegateID) != nil || root.subagents.get(d.ChildSessionID) != nil {
				t.Fatal("production reclamation left a resident runtime")
			}
			claim, state, err := c.TryClaim(true)
			if err != nil || claim == nil {
				t.Fatalf("healthy cold baseline: %+v %v", state, err)
			}
			if err := c.Abort(claim, ""); err != nil {
				t.Fatal(err)
			}
			switch fault {
			case "healthy":
				return
			case "descriptor", "wrong transcript ref":
				// Predicate-only corruption: not an admission-race stand-in.
				tree.mu.Lock()
				before := tree.durable[d.DelegateID].Descriptor
				tree.durable[d.DelegateID].Descriptor.TranscriptRef = ""
				if fault == "wrong transcript ref" {
					tree.durable[d.DelegateID].Descriptor.TranscriptRef = "local:" + root.ID()
				}
				tree.mu.Unlock()
				defer func() { tree.mu.Lock(); tree.durable[d.DelegateID].Descriptor = before; tree.mu.Unlock() }()
			case "transcript":
				path := schema.SessionTranscriptPath(root.stateDir, d.ChildSessionID)
				if err := os.Rename(path, path+".held"); err != nil {
					t.Fatal(err)
				}
				defer func() {
					if err := os.Rename(path+".held", path); err != nil {
						t.Error(err)
					}
				}()
			case "corrupt transcript":
				path := schema.SessionTranscriptPath(root.stateDir, d.ChildSessionID)
				original, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("invalid-json\n"), 0600); err != nil {
					t.Fatal(err)
				}
				defer func() {
					if err := os.WriteFile(path, original, 0600); err != nil {
						t.Error(err)
					}
				}()
			case "recovery":
				tree.mu.Lock()
				tree.live[d.DelegateID].recoveryRequired = true
				tree.mu.Unlock()
				defer func() { tree.mu.Lock(); tree.live[d.DelegateID].recoveryRequired = false; tree.mu.Unlock() }()
			case "reservation":
				r, err := tree.ReserveStart(rootDelegateActor(root.ID()), d.DelegateID)
				if err != nil {
					t.Fatal(err)
				}
				defer tree.AbortStart(r)
			case "open run", "shell work":
				r, err := tree.ReserveStart(rootDelegateActor(root.ID()), d.DelegateID)
				if err != nil {
					t.Fatal(err)
				}
				started, err := tree.CommitStart(r)
				if err != nil {
					t.Fatal(err)
				}
				defer func() {
					if _, err := tree.FailCommittedRestart(started.lease, delegatePermanentStartFailure(errors.New("fixture cancellation"), "construction_failed")); err != nil {
						t.Error(err)
					}
				}()
				if fault == "shell work" {
					token, err := tree.BeginShellWork(started.lease)
					// admitLeaseLocked requires a ready live binding: an actually
					// cold committed run cannot start process work yet.
					if !errors.Is(err, errDelegateTargetBusy) || token != (delegateWorkToken{}) {
						t.Fatalf("cold unready shell admission: %+v %v", token, err)
					}
				}
			}
			claim, state, err = c.TryClaim(true)
			if err != nil || claim != nil || !slices.ContainsFunc(state.Blockers, func(b RetirementBlocker) bool { return b.Category == "delegate" }) {
				t.Fatalf("cold %s concealed obligation: %+v %v", fault, state, err)
			}
		})
	}
}

func TestRetirementDelegateReclaimOwnsExactRuntime(t *testing.T) {
	t.Parallel()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	d := retirementIdleDelegate(t, root)
	original := tree.residentDelegateRuntime(d.DelegateID)
	reclaim, err := tree.ClaimRuntimeReclamation(tree.maxRetainedTerminal)
	if err != nil || reclaim == nil {
		t.Fatalf("reclaim: %v %v", reclaim, err)
	}
	if len(reclaim.entries) != 1 || reclaim.entries[0].runtime != original {
		t.Fatal("reclamation changed exact runtime identity")
	}
	claim, state, err := c.TryClaim(true)
	if err != nil || claim != nil {
		t.Fatalf("reclaim admitted retirement: %+v %v", state, err)
	}
	if err := tree.AbortRuntimeReclamation(reclaim); err != nil {
		t.Fatal(err)
	}
	if tree.residentDelegateRuntime(d.DelegateID) != original {
		t.Fatal("abort changed resident pointer")
	}
	claim, state, err = c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("settled reclaim blocked: %+v %v", state, err)
	}
	defer c.Abort(claim, "")
	_, exact, err := tree.retirementEvidence()
	if err != nil || len(exact) != 1 || exact[0] != original {
		t.Fatalf("evidence lost exact pointer: %v %v", exact, err)
	}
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

func TestRetirementDelegatePopulatedSourceRefusal(t *testing.T) {
	t.Parallel()
	for _, family := range []string{"outcome", "watch"} {
		t.Run(family, func(t *testing.T) {
			root, tree, c := newRetirementDelegateController(t)
			defer root.Close()
			d := retirementIdleDelegate(t, root)
			if err := root.reclaimDelegateRuntimeCapacity(tree.maxRetainedTerminal); err != nil {
				t.Fatal(err)
			}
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

func retirementAwait(t *testing.T, ready <-chan struct{}) {
	t.Helper()
	// TRIPWIRE: model/file rendezvous decides ordering, never elapsed time.
	select {
	case <-ready:
	case <-time.After(10 * time.Second): // TRIPWIRE: fixture rendezvous normally takes milliseconds; this only bounds a deadlock.
		t.Fatal("external dependency barrier was not reached")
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
	pending := len(root.subagents.reconstructing)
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

func TestRetirementDelegateEvidenceLeafFirstExactPointers(t *testing.T) {
	t.Parallel()
	root, tree, _ := newRetirementDelegateController(t)
	defer root.Close()
	parent := seedDelegateReclaimRuntime(t, tree, "parent", "", time.Unix(1, 0), true, false)
	child := seedDelegateReclaimRuntime(t, tree, "child", "parent", time.Unix(1, 0), true, false)
	// These permitted predicate-only seeds are not reconstruction/race fixtures.
	_, exact, err := tree.retirementEvidence()
	if err != nil || len(exact) != 2 || exact[0] != child || exact[1] != parent {
		t.Fatalf("leaf-first exact pointers = %v, err %v", exact, err)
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

func TestRetirementDelegateIdleInstallationOwnerBoundary(t *testing.T) {
	t.Parallel()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	d := retirementIdleDelegate(t, root)
	if err := root.reclaimDelegateRuntimeCapacity(tree.maxRetainedTerminal); err != nil {
		t.Fatal(err)
	}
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

// closedRetirementDelegateWithAttention appends and opens one attention item
// on an idle delegate, resolves it first when resolve is set, and closes the
// delegate's resumability. It returns the tree, the retirement controller and
// the delegate; the root closes with the test.
func closedRetirementDelegateWithAttention(t *testing.T, attentionID string, resolve bool) (*delegateTreeController, *RetirementController, delegateResult) {
	t.Helper()
	root, tree, c := newRetirementDelegateController(t)
	t.Cleanup(func() { root.Close() })
	d := retirementIdleDelegate(t, root)
	sub := root.subagents.get(d.ChildSessionID)
	if _, err := sub.sess.appendDelegateNotificationDurably(attentionID, attentionID+"-content"); err != nil {
		t.Fatal(err)
	}
	if _, err := tree.openDelegateAttention(d.DelegateID, attentionID); err != nil {
		t.Fatal(err)
	}
	if resolve {
		if err := sub.sess.resolveAttentionDurably([]string{attentionID}, delegateAttentionConsumed); err != nil {
			t.Fatal(err)
		}
	}
	plans, err := tree.CloseResumability(rootDelegateActor(root.ID()), d.DelegateID, "closure-sentinel")
	if err != nil {
		t.Fatal(err)
	}
	if err := root.executeDelegateMutationPlans(plans); err != nil {
		t.Fatal(err)
	}
	return tree, c, d
}

// retirementDelegateWithPendingTranscriptAttention appends one attention item
// to a live idle delegate's transcript without opening it, so the transcript
// owes the item while the controller holds no wake for it.
func retirementDelegateWithPendingTranscriptAttention(t *testing.T, attentionID string) (*Session, *delegateTreeController, *RetirementController, delegateResult) {
	t.Helper()
	root, tree, c := newRetirementDelegateController(t)
	d := retirementIdleDelegate(t, root)
	sub := root.subagents.get(d.ChildSessionID)
	if _, err := sub.sess.appendDelegateNotificationDurably(attentionID, attentionID+"-content"); err != nil {
		t.Fatal(err)
	}
	return root, tree, c, d
}

// The other direction of the closed-delegate rule: ignoring a closed
// delegate's wakes never lets unresolved attention in its transcript through,
// whether its runtime is resident or not.
func TestRetirementDelegateUnresolvedAttentionOfClosedDelegateBlocks(t *testing.T) {
	t.Parallel()
	_, c, _ := closedRetirementDelegateWithAttention(t, "attention-unresolved-at-closure", false)
	claim, state, err := c.TryClaim(true)
	if claim != nil {
		c.Abort(claim, "")
	}
	if claim != nil || err != nil {
		t.Fatalf("unresolved attention of a closed delegate escaped: %+v %v", state, err)
	}
}

// The fold is the full read's witness for pending attention even when no
// in-memory wake exists, which is why the full read drops the wake check.
func TestRetirementDelegatePendingTranscriptAttentionWithoutWakeBlocks(t *testing.T) {
	t.Parallel()
	root, tree, c, d := retirementDelegateWithPendingTranscriptAttention(t, "attention-pending-no-wake")
	defer root.Close()
	// The store row is the whole witness now: there is no in-memory wake
	// mirror to be absent, and a pending unheld row always raises the flag.
	rows := pendingAttentionRowsForTest(t, tree, d.DelegateID)
	if len(rows) != 1 || rows[0].HeldThrough != 0 || !needsAttentionForTest(t, tree, d.DelegateID) {
		t.Fatalf("fixture = rows:%#v, want one pending unheld row raising NeedsAttention", rows)
	}
	claim, state, err := c.TryClaim(true)
	if claim != nil {
		_ = c.Abort(claim, "")
	}
	if claim != nil || err != nil {
		t.Fatalf("pending transcript attention without a wake escaped: %+v %v", state, err)
	}
	if !slices.ContainsFunc(state.Blockers, func(b RetirementBlocker) bool {
		return b.Category == "delegate" && b.DelegateID == d.DelegateID
	}) {
		t.Fatalf("pending transcript attention lost its owner: %+v", state)
	}
}

// A closed delegate with pending transcript attention but no in-memory wake is
// the case that forbids skipping its fold: after a cold restore the projection
// rebuilds no wake for a closed delegate, and the transcript is the only
// witness.
func TestRetirementDelegatePendingTranscriptAttentionOfClosedDelegateWithoutWakeBlocks(t *testing.T) {
	t.Parallel()
	root, tree, c, d := retirementDelegateWithPendingTranscriptAttention(t, "attention-pending-closed-no-wake")
	defer root.Close()
	closeDelegateControllerResumability(t, tree, d.DelegateID, "closure-sentinel")
	tree.mu.Lock()
	wakes := len(attentionWakeIDsOf(tree, d.DelegateID))
	aggregate := tree.durable[d.DelegateID]
	closed := aggregate != nil && aggregate.Phase == delegatestore.PhaseClosed && !aggregate.Resumable
	tree.mu.Unlock()
	rows := pendingAttentionRowsForTest(t, tree, d.DelegateID)
	if !closed || len(rows) != 1 || rows[0].HeldThrough != 0 {
		t.Fatalf("fixture = wakes:%d closed:%t rows:%#v, want a closed delegate with the pending store row", wakes, closed, rows)
	}
	claim, state, err := c.TryClaim(true)
	if claim != nil {
		_ = c.Abort(claim, "")
	}
	if claim != nil || err != nil {
		t.Fatalf("pending attention of a closed delegate without a wake escaped: %+v %v", state, err)
	}
	if !slices.ContainsFunc(state.Blockers, func(b RetirementBlocker) bool {
		return b.Category == "delegate" && b.DelegateID == d.DelegateID
	}) {
		t.Fatalf("pending attention of a closed delegate lost its owner: %+v", state)
	}
}

// The non-blocking read has no transcript folds, so it keeps the wake check as
// its in-memory proxy: a resumable delegate's wake reports, a closed
// delegate's retained wake stays quiet (Resumable alone proves not closed).
func TestRetirementNonBlockingEvidenceWakeScope(t *testing.T) {
	t.Parallel()
	const delegateID = "dlg_target"
	t.Run("closed delegate wake is quiet", func(t *testing.T) {
		t.Parallel()
		const attentionID = "attention-closed-wake-quiet"
		c, _ := newDelegateControllerTestHarness(t, 1, 1)
		seedDelegateControllerIdle(t, c, delegateID, "")
		closeDelegateControllerResumability(t, c, delegateID, "closure-sentinel")
		if !c.noteDelegateAttention(delegateID, attentionID) {
			t.Fatal("fixture did not retain the closed delegate's wake")
		}
		for _, blocker := range c.retirementNonBlockingEvidenceRead(true) {
			if blocker.Category == "delegate" && blocker.DelegateID == delegateID {
				t.Fatalf("closed delegate's retained wake reported as a blocker: %+v", blocker)
			}
		}
	})
	t.Run("resumable delegate wake reports", func(t *testing.T) {
		t.Parallel()
		const attentionID = "attention-open-wake-reported"
		c, _ := newDelegateControllerTestHarness(t, 1, 1)
		seedDelegateControllerIdle(t, c, delegateID, "")
		if !c.noteDelegateAttention(delegateID, attentionID) {
			t.Fatal("fixture did not note the wake")
		}
		found := false
		for _, blocker := range c.retirementNonBlockingEvidenceRead(true) {
			if blocker.Category == "delegate" && blocker.DelegateID == delegateID {
				found = true
			}
		}
		if !found {
			t.Fatal("a resumable delegate's noted wake disappeared from the non-blocking read")
		}
	})
}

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

func TestRetirementDelegateAttentionSourceRefusal(t *testing.T) {
	t.Parallel()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	cold := retirementIdleDelegate(t, root)
	if err := root.reclaimDelegateRuntimeCapacity(tree.maxRetainedTerminal); err != nil {
		t.Fatal(err)
	}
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

// The eligibility direction of the same owner: while the original attention
// source is pending the tree must deny a claim, and only the real owner's
// settlement of that exact source restores eligibility.
func TestRetirementDelegateAttentionPendingBlocks(t *testing.T) {
	t.Parallel()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	d := retirementIdleDelegate(t, root)
	sub := root.subagents.get(d.ChildSessionID)
	const attentionID = "attention-pending-sentinel"
	if _, err := sub.sess.appendDelegateNotificationDurably(attentionID, "attention-pending-content"); err != nil {
		t.Fatal(err)
	}
	if _, err := tree.openDelegateAttention(d.DelegateID, attentionID); err != nil {
		t.Fatal(err)
	}
	tree.mu.Lock()
	_, pending := attentionWakeIDsOf(tree, d.DelegateID)[attentionID]
	tree.mu.Unlock()
	if !pending {
		t.Fatal("original attention source was not populated")
	}
	claim, state, err := c.TryClaim(true)
	if claim != nil {
		if abortErr := c.Abort(claim, ""); abortErr != nil {
			t.Fatal(abortErr)
		}
	}
	if claim != nil || err != nil {
		t.Fatalf("pending attention escaped: %+v %v", state, err)
	}
	if !slices.ContainsFunc(state.Blockers, func(b RetirementBlocker) bool {
		return b.Category == "delegate" && b.DelegateID == d.DelegateID
	}) {
		t.Fatalf("pending attention lost its original owner: %+v", state)
	}
	if !root.driveDelegateAttention(sub) {
		t.Fatal("real attention owner did not accept original source")
	}
	retirementSettleDelegate(t, root, d)
	if rows := pendingAttentionRowsForTest(t, tree, d.DelegateID); len(rows) != 0 {
		t.Fatalf("original attention was not settled: rows=%#v", rows)
	}
	claim, state, err = c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("settled attention blocks: %+v %v", state, err)
	}
	c.Abort(claim, "")
}

// retirementEvidence must answer whether a delegate owes unheld attention while
// it still holds c.mu: FinishGeneration mutates the same durable aggregate under
// that lock. An unheld row blocks retirement on open and closed delegates; a
// stop-held or journal-resolved row does not.
func TestRetirementEvidenceSnapshotsUnheldAttentionUnderLock(t *testing.T) {
	t.Parallel()
	root, tree, _ := newRetirementDelegateController(t)
	defer root.Close()
	open := retirementIdleDelegate(t, root)
	closed := retirementIdleDelegate(t, root)
	tree.mu.Lock()
	tree.durable[closed.DelegateID].Phase = delegatestore.PhaseClosed
	tree.mu.Unlock()
	defer func() {
		tree.mu.Lock()
		tree.durable[closed.DelegateID].Phase = delegatestore.PhaseIdle
		tree.mu.Unlock()
	}()
	blocked := func(blockers []RetirementBlocker) bool {
		return slices.ContainsFunc(blockers, func(b RetirementBlocker) bool {
			return b.Category == "delegate" && (b.DelegateID == open.DelegateID || b.DelegateID == closed.DelegateID)
		})
	}
	attentionIDs := make(map[string]string, 2)
	for _, d := range []delegateResult{open, closed} {
		attentionID := "attention-retirement-" + d.DelegateID
		sub := root.subagents.get(d.ChildSessionID)
		if _, err := sub.sess.appendDelegateNotificationDurably(attentionID, "unheld "+d.DelegateID); err != nil {
			t.Fatalf("append attention for %s: %v", d.DelegateID, err)
		}
		attentionIDs[d.DelegateID] = attentionID
	}
	blockers, _, err := tree.retirementEvidence()
	if err != nil {
		t.Fatalf("retirementEvidence: %v", err)
	}
	if !blocked(blockers) {
		t.Fatalf("unheld attention on open and closed delegates did not block retirement: %+v", blockers)
	}
	// The stop holds one row quiet; the journal resolution spends the other.
	tree.mu.Lock()
	_, err = tree.appendLocked(attentionHeldEvent(open.DelegateID, attentionIDs[open.DelegateID], 1))
	tree.mu.Unlock()
	if err != nil {
		t.Fatalf("hold the open delegate's row: %v", err)
	}
	if err := tree.forgetDelegateAttention(closed.DelegateID, attentionIDs[closed.DelegateID]); err != nil {
		t.Fatalf("resolve the closed delegate's row: %v", err)
	}
	blockers, _, err = tree.retirementEvidence()
	if err != nil {
		t.Fatalf("retirementEvidence after settlement: %v", err)
	}
	if blocked(blockers) {
		t.Fatalf("held or resolved attention still blocked retirement: %+v", blockers)
	}

	// A concurrent FinishGeneration mutates the same durable aggregate. Reading
	// the queue without the controller lock is a data race; this phase fails
	// under -race before the snapshot is taken under the lock.
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	const raceDelegates = 32
	for i := range raceDelegates {
		seedDelegateControllerRunning(t, c, fmt.Sprintf("dlg_race_%d", i), "")
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				_, _, _ = c.retirementEvidence()
			}
		}
	})
	for i := range raceDelegates {
		lease := delegateLease{delegateID: fmt.Sprintf("dlg_race_%d", i), generation: 1}
		if _, err := c.FinishGeneration(lease, delegateFinish{outcome: delegatestore.OutcomeCompleted, reason: "completed"}); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("FinishGeneration %d: %v", i, err)
		}
	}
	close(stop)
	wg.Wait()
}

func TestRetirementDelegateQuietSourceAndBoundRuntime(t *testing.T) {
	t.Parallel()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	d := retirementIdleDelegate(t, root)
	adapter := &retirementModelBarrier{name: "openai", sessionID: d.ChildSessionID, entered: make(chan struct{}), resume: make(chan struct{})}
	var release sync.Once
	defer release.Do(func() { close(adapter.resume) })
	root.client.Register(adapter)
	if result := (delegateRuntime{owner: root}).send(context.Background(), d.DelegateID, "quiet-source-sentinel", 0).result; result.Err != nil {
		t.Fatal(result.Err)
	}
	retirementAwait(t, adapter.entered)
	tree.mu.Lock()
	live := tree.live[d.DelegateID]
	lease, original := live.binding.lease, live.runtime
	now := live.activityAt.Add(delegateQuietWindow)
	tree.mu.Unlock()
	// This source reports through the real activity API using a controlled
	// timestamp. Earlier asynchronous wall-clock activity cannot invalidate the
	// exact quiet stretch while its publication is deliberately held here.
	if err := tree.ReportActivity(lease, now); err != nil {
		t.Fatal(err)
	}
	now = now.Add(delegateQuietWindow)
	quiet, err := tree.BeginQuietAttention(root, lease, now)
	if err != nil || quiet == nil {
		t.Fatalf("original quiet owner: %v", err)
	}
	before, err := tree.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	claim, state, err := c.TryClaim(true)
	if err != nil || claim != nil {
		t.Fatalf("populated quiet/running binding admitted retirement: %+v %v", state, err)
	}
	duplicate, err := tree.BeginQuietAttention(root, lease, now)
	if err != nil || duplicate != nil {
		t.Fatalf("duplicate quiet entry did not refuse existing source: %v", err)
	}
	tree.mu.Lock()
	exact := tree.quietClaims[quiet.token] == quiet && tree.live[d.DelegateID].quietClaim == quiet && tree.live[d.DelegateID].binding.lease == lease
	tree.mu.Unlock()
	if !exact {
		t.Fatal("refusal replaced original quiet source/generation")
	}
	// A successful fence with a running binding is unreachable. This is direct
	// no-fence refusal, not coverage of the defensive fenced-binding guard.
	durableBefore := retirementDelegateDurableState(t, tree)
	tree.releaseRetiredRuntimes(map[string]*Session{d.DelegateID: original})
	if tree.residentDelegateRuntime(d.DelegateID) != original {
		t.Fatal("unfenced release detached real bound runtime")
	}
	if !bytes.Equal(durableBefore, retirementDelegateDurableState(t, tree)) {
		t.Fatal("unfenced release changed original durable state")
	}
	after, err := tree.store.Load()
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("refusal changed original quiet generation records: %v", err)
	}
	deferred, err := root.appendQuietAttentionAtTurnBoundary(quiet.attentionID, quiet.content)
	if err != nil || deferred {
		t.Fatalf("original quiet append: deferred=%v %v", deferred, err)
	}
	if err := tree.CompleteQuietAttention(quiet, true); err != nil {
		t.Fatal(err)
	}
	if err := root.armDelegateAttention(quiet.attentionID); err != nil {
		t.Fatal(err)
	}
	retirementAwait(t, quiet.done)
	fold, err := readDelegateAttentionFold(transcriptPath(root.stateDir, root.ID()), root.ID())
	if err != nil || !slices.Contains(fold.pendingIDs(), quiet.attentionID) || fold.content[quiet.attentionID].Text() != quiet.content {
		t.Fatalf("original quiet identity/content not durably published: %v", err)
	}
	release.Do(func() { close(adapter.resume) })
	retirementSettleDelegate(t, root, d)
	claim, state, err = c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("settled quiet source blocks: %+v %v", state, err)
	}
	c.Abort(claim, "")
}

// A daemon steer the root has queued but not consumed is retained input: it
// blocks retirement as root-owned input, retirement leaves the persisted queue
// bytes alone, and consuming it lets retirement claim.
func TestRetirementRetainedRootSteeringBlocksUntilConsumed(t *testing.T) {
	t.Parallel()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	if err := root.steerKind("retained-root-sentinel", events.SteeringKindNoteHandoff); err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(queuesFilePath(root.stateDir, root.ID()))
	if err != nil {
		t.Fatal(err)
	}
	steering, err := loadQueues(root.stateDir, root.ID())
	if err != nil || len(steering) != 1 || steering[0].Text != "retained-root-sentinel" {
		t.Fatalf("persisted root queue missing: %#v %v", steering, err)
	}
	claim, state, err := retirementClaimAfterFirstTurn(root, c)
	if err != nil || claim != nil {
		t.Fatalf("retained root input admitted retirement: %+v %v", state, err)
	}
	blockers, _, err := tree.retirementEvidence()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(blockers, func(b RetirementBlocker) bool {
		return b.Category == "input" && b.SessionID == root.ID() && b.DelegateID == ""
	}) || len(root.retirementInputBlockers()) == 0 {
		t.Fatalf("retained root input not reported as root-owned: %+v", blockers)
	}
	preserved, err := os.ReadFile(queuesFilePath(root.stateDir, root.ID()))
	if err != nil || !bytes.Equal(original, preserved) {
		t.Fatalf("retirement changed persisted root input: %v", err)
	}
	root.injectDrainedSteering()
	claim, state, err = retirementClaimAfterFirstTurn(root, c)
	if err != nil || claim == nil {
		t.Fatalf("consumed root input blocks: %+v %v", state, err)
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
			lease := tree.live[d.DelegateID].binding.lease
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
	// TRIPWIRE: stop.done/driver evidence determines completion, not the timeout.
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
