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

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/schema"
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

func TestRetirementColdDelegateEvidence(t *testing.T) {
	t.Parallel()
	for _, fault := range []string{"healthy", "descriptor", "wrong transcript ref", "transcript", "corrupt transcript", "recovery", "reservation", "open run", "shell work"} {
		t.Run(fault, func(t *testing.T) {
			root, tree, c := newRetirementDelegateController(t)
			defer root.Close()
			d := retirementColdIdleDelegate(t, root, tree)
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
	lease, original := live.binding.Lease(), live.runtime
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
	exact := tree.quietClaims[quiet.token] == quiet && tree.live[d.DelegateID].quietClaim == quiet && tree.live[d.DelegateID].binding.Lease() == lease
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
	fold, err := attentionfold.Read(transcriptPath(root.stateDir, root.ID()), root.ID())
	if err != nil || !slices.Contains(fold.PendingIDs(), quiet.attentionID) || fold.Content[quiet.attentionID].Text() != quiet.content {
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
