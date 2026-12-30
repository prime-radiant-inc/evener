package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/llm"
)

// TestClaimRuntimeReclamation_NilController covers the nil-controller guard
// (lines 38-39).
func TestClaimRuntimeReclamation_NilController(t *testing.T) {
	t.Parallel()
	var c *delegateTreeController
	_, err := c.ClaimRuntimeReclamation(1)
	if err == nil {
		t.Fatal("expected error for nil controller")
	}
}

// TestClaimRuntimeReclamation_ZeroRequired covers the required<=0 path
// (lines 41-42).
func TestClaimRuntimeReclamation_ZeroRequired(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	claim, err := c.ClaimRuntimeReclamation(0)
	if err != nil || claim != nil {
		t.Fatalf("expected nil claim, nil error for required=0, got claim=%v err=%v", claim, err)
	}
	claim, err = c.ClaimRuntimeReclamation(-1)
	if err != nil || claim != nil {
		t.Fatalf("expected nil claim, nil error for required<0, got claim=%v err=%v", claim, err)
	}
}

// TestClaimRuntimeReclamation_Closing covers the closing path (lines 46-47).
func TestClaimRuntimeReclamation_Closing(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	c.mu.Lock()
	c.closing = true
	c.mu.Unlock()
	_, err := c.ClaimRuntimeReclamation(1)
	if err == nil {
		t.Fatal("expected error for closing controller")
	}
}

// TestClaimRuntimeReclamation_NoResident covers the needed<=0 path
// (lines 56-58) where there are no resident terminal runtimes to reclaim.
func TestClaimRuntimeReclamation_NoResident(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	claim, err := c.ClaimRuntimeReclamation(1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if claim != nil {
		t.Fatal("expected nil claim when no resident terminal runtimes")
	}
}

func TestDelegateRuntimeReclaim_UsesPublicMaxRetainedTerminalDefault2048(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	if got := c.maxRetainedTerminal; got != defaultMaxRetainedTerminal {
		t.Fatalf("controller max_retained_terminal = %d, want public default %d", got, defaultMaxRetainedTerminal)
	}
}

func TestDelegateRuntimeReclaim_ClaimsOnlyQuiescentTerminalSubtrees(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 8, 4)
	c.maxRetainedTerminal = 2
	eligible := seedDelegateReclaimRuntime(t, c, "dlg_eligible", "", time.Unix(10, 0).UTC(), false, false)
	blocked := seedDelegateReclaimRuntime(t, c, "dlg_blocked", "", time.Unix(5, 0).UTC(), false, false)
	seedDelegateControllerRunning(t, c, "dlg_running_child", "dlg_blocked")

	claim, err := c.ClaimRuntimeReclamation(1)
	if err != nil {
		t.Fatalf("ClaimRuntimeReclamation: %v", err)
	}
	if claim == nil || !reflect.DeepEqual(reclamationDelegateIDs(claim), []string{"dlg_eligible"}) {
		t.Fatalf("claimed runtimes = %#v, want only quiescent dlg_eligible", claim)
	}
	if got := claim.entries[0].runtime; got != eligible {
		t.Fatalf("claimed runtime = %p, want exact eligible runtime %p", got, eligible)
	}
	if got := c.live["dlg_blocked"].runtime; got != blocked {
		t.Fatalf("blocked subtree runtime changed during claim: got %p want %p", got, blocked)
	}
}

func TestDelegateRuntimeReclaim_RefusesSubtreeUnderLaneHandoff(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 8, 4)
	c.maxRetainedTerminal = 2
	seedDelegateReclaimRuntime(t, c, "dlg_fenced", "", time.Unix(10, 0).UTC(), false, false)
	seedDelegateReclaimRuntime(t, c, "dlg_free", "", time.Unix(9, 0).UTC(), false, false)
	if admission := c.beginSubtreeLaneHandoff("dlg_fenced"); admission != laneHandoffAcquired {
		t.Fatalf("begin handoff admission = %v, want acquired", admission)
	}
	defer c.endSubtreeLaneHandoff("dlg_fenced")

	claim, err := c.ClaimRuntimeReclamation(1)
	if err != nil {
		t.Fatalf("ClaimRuntimeReclamation: %v", err)
	}
	if claim == nil {
		t.Fatal("capacity reclamation claimed nothing with one free candidate")
	}
	defer func() { _ = c.AbortRuntimeReclamation(claim) }()
	if got := reclamationDelegateIDs(claim); !reflect.DeepEqual(got, []string{"dlg_free"}) {
		t.Fatalf("claimed runtimes = %v, want only the unfenced dlg_free", got)
	}
}

// TestSubtreeLaneHandoffAllowsReclaimingClose covers the other side: while a
// reclamation claim is held, a session close racing it must still acquire the
// handoff for its own child lanes. Independent handoffs are refused later by
// the quiescence snapshot, which still sees the claim as active.
func TestSubtreeLaneHandoffAllowsReclaimingClose(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 8, 4)
	seedDelegateReclaimRuntime(t, c, "dlg_coordinator", "", time.Unix(10, 0).UTC(), false, false)
	c.mu.Lock()
	c.reclaiming["dlg_coordinator"] = 1
	active := c.runtimeReclamationIntersectsProcessWorkLocked(c.subtreeMembersLocked("dlg_coordinator"))
	c.mu.Unlock()
	if !active {
		t.Fatal("reclaiming subtree does not read as active")
	}
	if admission := c.beginSubtreeLaneHandoff("dlg_coordinator"); admission != laneHandoffAcquired {
		t.Fatalf("begin handoff admission = %v, want acquired for the reclaiming close", admission)
	}
	c.endSubtreeLaneHandoff("dlg_coordinator")
	c.mu.Lock()
	delete(c.reclaiming, "dlg_coordinator")
	c.mu.Unlock()
}

// TestCapacityReclaimKeepsChildLaneLocked covers the residency-only contract on
// a real isolation lane: capacity reclamation releases the runtime without
// touching the delegate's lane. The lane stays registered and locked with its
// dirty contents intact, because the delegate it belongs to is still resumable
// and its next cold restore runs in that lane.
func TestCapacityReclaimKeepsChildLaneLocked(t *testing.T) {
	r := newWorktreeRepo(t)
	childID, lanePath, _ := r.seedIsolationLane(t)
	const parentID = "dlg_parent_reclaim"
	parentSess := newSession(t)
	childSess := newSession(t)
	c := r.s.delegateController
	parentSess.delegateController = c
	parentSess.owningDelegateID = parentID
	childSess.delegateController = c

	c.mu.Lock()
	childAggregate := c.durable[childID]
	if childAggregate == nil {
		c.mu.Unlock()
		t.Fatalf("child aggregate %s is missing", childID)
	}
	childAggregate.Descriptor.ParentDelegateID = parentID
	childAggregate.Phase = delegatestore.PhaseIdle
	if c.delegateChildren[parentID] == nil {
		c.delegateChildren[parentID] = make(map[string]struct{})
	}
	c.delegateChildren[parentID][childID] = struct{}{}
	childLive := c.live[childID]
	childLive.binding = nil
	childLive.runtime = childSess
	c.mu.Unlock()
	if err := os.WriteFile(filepath.Join(lanePath, "keep-me.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatalf("dirty child lane: %v", err)
	}
	seedDelegateReclaimRuntimeSession(t, c, parentID, "", time.Unix(20, 0).UTC(), false, false, parentSess)
	c.maxRetainedTerminal = 1

	if registered, locked, reason := r.laneLocked(t, lanePath); !registered || !locked {
		t.Fatalf("fixture: child lane registered=%t locked=%t (%q) before reclamation", registered, locked, reason)
	}
	if err := r.s.reclaimDelegateRuntimeCapacity(1); err != nil {
		t.Fatalf("reclaim capacity: %v", err)
	}
	if registered, locked, reason := r.laneLocked(t, lanePath); !registered || !locked {
		t.Fatalf("residency-only reclamation deregistered or unlocked the kept child lane (registered=%t locked=%t, %q)", registered, locked, reason)
	}
	if _, err := os.Stat(lanePath); err != nil {
		t.Fatalf("dirty child lane was removed instead of kept: %v", err)
	}
	if aggregate := delegateAggregateSnapshot(t, c, childID); !aggregate.Resumable {
		t.Fatalf("child delegate lost resumability across reclamation: %+v", aggregate)
	}
}

// TestDelegateRuntimeReclaim_SubtreeWithANeverRunMemberIsRefused pins the
// other half of claimableRuntimeSubtreeLocked's terminal check. A member that
// was created but has never run sits in PhaseIdle, so the phase clause alone
// would accept it; only the "no outcome yet" half of the check refuses it,
// and that refusal must still bail the whole subtree, the same as a running
// child does above.
func TestDelegateRuntimeReclaim_SubtreeWithANeverRunMemberIsRefused(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 8, 4)
	c.maxRetainedTerminal = 2
	eligible := seedDelegateReclaimRuntime(t, c, "dlg_eligible", "", time.Unix(10, 0).UTC(), false, false)
	blocked := seedDelegateReclaimRuntime(t, c, "dlg_blocked", "", time.Unix(5, 0).UTC(), false, false)
	seedDelegateControllerIdle(t, c, "dlg_never_run", "dlg_blocked")

	claim, err := c.ClaimRuntimeReclamation(1)
	if err != nil {
		t.Fatalf("ClaimRuntimeReclamation: %v", err)
	}
	if claim == nil || !reflect.DeepEqual(reclamationDelegateIDs(claim), []string{"dlg_eligible"}) {
		t.Fatalf("claimed runtimes = %#v, want only quiescent dlg_eligible", claim)
	}
	if got := claim.entries[0].runtime; got != eligible {
		t.Fatalf("claimed runtime = %p, want exact eligible runtime %p", got, eligible)
	}
	if got := c.live["dlg_blocked"].runtime; got != blocked {
		t.Fatalf("blocked subtree runtime changed during claim: got %p want %p", got, blocked)
	}
}

func TestDelegateRuntimeReclaim_ReleasesPostorderAfterUnlock(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 8, 4)
	c.maxRetainedTerminal = 2
	parent := seedDelegateReclaimRuntime(t, c, "dlg_parent", "", time.Unix(10, 0).UTC(), false, false)
	child := seedDelegateReclaimRuntime(t, c, "dlg_child", "dlg_parent", time.Unix(20, 0).UTC(), false, false)
	root := &Session{delegateController: c}
	c.rootRuntime = root
	byRuntime := map[*Session]string{parent: "dlg_parent", child: "dlg_child"}
	var closed []string
	root.cfg.testOnly.delegateRuntimeReclaimClose = func(runtime *Session) {
		if !c.mu.TryLock() {
			t.Fatal("runtime close ran while the delegate controller mutex was held")
		}
		c.mu.Unlock()
		closed = append(closed, byRuntime[runtime])
	}

	if err := root.reclaimDelegateRuntimeCapacity(1); err != nil {
		t.Fatalf("reclaimDelegateRuntimeCapacity: %v", err)
	}
	if !reflect.DeepEqual(closed, []string{"dlg_child", "dlg_parent"}) {
		t.Fatalf("close order = %v, want postorder [dlg_child dlg_parent]", closed)
	}
}

func TestDelegateRuntimeReclaim_ClearsOnlyExactResidentPointers(t *testing.T) {
	t.Run("exact pointer clears", func(t *testing.T) {
		c, _ := newDelegateControllerTestHarness(t, 4, 2)
		c.maxRetainedTerminal = 1
		runtime := seedDelegateReclaimRuntime(t, c, "dlg_target", "", time.Unix(10, 0).UTC(), false, false)
		claim, err := c.ClaimRuntimeReclamation(1)
		if err != nil {
			t.Fatalf("ClaimRuntimeReclamation: %v", err)
		}
		if err := c.CompleteRuntimeReclamation(claim, map[string]*Session{"dlg_target": runtime}); err != nil {
			t.Fatalf("CompleteRuntimeReclamation: %v", err)
		}
		c.mu.Lock()
		got := c.live["dlg_target"].runtime
		c.mu.Unlock()
		if got != nil {
			t.Fatalf("completion retained exact closed runtime %p", got)
		}
	})

	t.Run("replacement pointer survives", func(t *testing.T) {
		c, _ := newDelegateControllerTestHarness(t, 4, 2)
		c.maxRetainedTerminal = 1
		oldRuntime := seedDelegateReclaimRuntime(t, c, "dlg_target", "", time.Unix(10, 0).UTC(), false, false)
		claim, err := c.ClaimRuntimeReclamation(1)
		if err != nil {
			t.Fatalf("ClaimRuntimeReclamation: %v", err)
		}
		replacement := &Session{id: "replacement"}
		c.mu.Lock()
		c.live["dlg_target"].runtime = replacement
		c.mu.Unlock()
		if err := c.CompleteRuntimeReclamation(claim, map[string]*Session{"dlg_target": oldRuntime}); err != nil {
			t.Fatalf("CompleteRuntimeReclamation: %v", err)
		}
		c.mu.Lock()
		got := c.live["dlg_target"].runtime
		c.mu.Unlock()
		if got != replacement {
			t.Fatalf("completion cleared replacement runtime: got %p want %p", got, replacement)
		}
	})
}

func TestDelegateRuntimeReclaim_PrefersClosedThenAcknowledgedThenOldestThenID(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 16, 4)
	c.maxRetainedTerminal = 5
	seedDelegateReclaimRuntime(t, c, "dlg_unacked_c", "", time.Unix(30, 0).UTC(), false, false)
	seedDelegateReclaimRuntime(t, c, "dlg_acknowledged", "", time.Unix(40, 0).UTC(), true, false)
	seedDelegateReclaimRuntime(t, c, "dlg_unacked_b", "", time.Unix(20, 0).UTC(), false, false)
	seedDelegateReclaimRuntime(t, c, "dlg_closed", "", time.Unix(50, 0).UTC(), false, true)
	seedDelegateReclaimRuntime(t, c, "dlg_unacked_a", "", time.Unix(20, 0).UTC(), false, false)

	claim, err := c.ClaimRuntimeReclamation(5)
	if err != nil {
		t.Fatalf("ClaimRuntimeReclamation: %v", err)
	}
	want := []string{"dlg_closed", "dlg_acknowledged", "dlg_unacked_a", "dlg_unacked_b", "dlg_unacked_c"}
	if got := reclamationRootIDs(claim); !reflect.DeepEqual(got, want) {
		t.Fatalf("reclamation preference = %v, want %v", got, want)
	}
}

func TestDelegateRuntimeReclaim_InsufficientCapacityFailsBeforeIDMintOrConstruction(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 8, 4)
	c.maxRetainedTerminal = 1
	seedDelegateReclaimRuntime(t, c, "dlg_blocked", "", time.Unix(5, 0).UTC(), false, false)
	seedDelegateControllerRunning(t, c, "dlg_running_child", "dlg_blocked")
	minted := 0
	c.newDelegateID = func() string {
		minted++
		return "dlg_unexpected"
	}
	root := &Session{delegateController: c}
	c.rootRuntime = root
	constructed := 0
	root.cfg.testOnly.delegateRuntimeReclaimClose = func(*Session) { constructed++ }

	if err := root.reclaimDelegateRuntimeCapacity(1); err == nil || !strings.Contains(err.Error(), "retained delegate limit reached") {
		t.Fatalf("reclamation error = %v, want retained-limit refusal", err)
	}
	if minted != 0 || constructed != 0 {
		t.Fatalf("refused admission minted %d IDs and closed/constructed %d runtimes, want zero side effects", minted, constructed)
	}
}

func TestDelegateRuntimeReclaim_CreateAndColdRestoreTriggerReclamation(t *testing.T) {
	t.Run("create", func(t *testing.T) {
		root, _, _ := newDelegateResourceBootstrapSession(t)
		root.delegateController.maxRetainedTerminal = 1
		resident := seedDelegateReclaimRuntime(t, root.delegateController, "dlg_old", "", time.Unix(5, 0).UTC(), false, false)
		var closed []*Session
		root.cfg.testOnly.delegateRuntimeReclaimClose = func(runtime *Session) { closed = append(closed, runtime) }
		wantErr := errors.New("stop after reclamation before child construction")
		root.cfg.testOnly.subagentPrepareFault = func(point string) error {
			if point == "new_session" {
				return wantErr
			}
			return nil
		}

		result := root.createDelegate(context.Background(), delegateArgs{Task: "admission reclaims first"})
		if !errors.Is(result.Err, wantErr) {
			t.Fatalf("createDelegate error = %v, want post-reclamation construction fault", result.Err)
		}
		if !reflect.DeepEqual(closed, []*Session{resident}) {
			t.Fatalf("create reclamation closed = %v, want exact old runtime %p", closed, resident)
		}
	})

	t.Run("cold_restore", func(t *testing.T) {
		root, _, _ := newDelegateResourceBootstrapSession(t)
		root.delegateController.maxRetainedTerminal = 1
		resident := seedDelegateReclaimRuntime(t, root.delegateController, "dlg_old", "", time.Unix(5, 0).UTC(), false, false)
		root.delegateController.mu.Lock()
		target := delegateControllerCreatedEvent("dlg_restore", "")
		target.Created.Descriptor.OwnerSessionID = root.ID()
		_, err := root.delegateController.appendLocked(target)
		root.delegateController.mu.Unlock()
		if err != nil {
			t.Fatalf("seed restore target: %v", err)
		}
		reservation, err := root.delegateController.ReserveStart(rootDelegateActor(root.ID()), "dlg_restore")
		if err != nil {
			t.Fatalf("ReserveStart: %v", err)
		}
		started, err := root.delegateController.CommitStart(reservation)
		if err != nil {
			t.Fatalf("CommitStart: %v", err)
		}
		var closed []*Session
		root.cfg.testOnly.delegateRuntimeReclaimClose = func(runtime *Session) { closed = append(closed, runtime) }
		if _, _, err := (delegateRuntime{owner: root}).restoreIdle(started); err == nil {
			t.Fatal("restoreIdle unexpectedly found missing committed session metadata")
		}
		if !reflect.DeepEqual(closed, []*Session{resident}) {
			t.Fatalf("cold restore reclamation closed = %v, want exact old runtime %p", closed, resident)
		}
		_, _ = root.delegateController.FinishGeneration(started.lease, delegateFinish{outcome: delegatestore.OutcomeFailed, reason: "test_cleanup"})
	})
}

func TestDelegateRuntimeReclaim_NoTimerUnloadEventOrStableDataDeletion(t *testing.T) {
	c, path := newDelegateControllerTestHarness(t, 4, 2)
	c.maxRetainedTerminal = 1
	runtime := seedDelegateReclaimRuntime(t, c, "dlg_target", "", time.Unix(10, 0).UTC(), false, false)
	before := readDelegateControllerFile(t, path)
	beforeAggregate := cloneDelegateControllerState(t, c.durable)["dlg_target"]

	for range 3 {
		if got := c.Snapshot().rows[0].id; got != "dlg_target" {
			t.Fatalf("idle observation changed stable identity to %q", got)
		}
	}
	c.mu.Lock()
	stillResident := c.live["dlg_target"].runtime
	c.mu.Unlock()
	if stillResident != runtime {
		t.Fatalf("idle observation reclaimed runtime without admission: got %p want %p", stillResident, runtime)
	}
	claim, err := c.ClaimRuntimeReclamation(1)
	if err != nil {
		t.Fatalf("ClaimRuntimeReclamation: %v", err)
	}
	if err := c.CompleteRuntimeReclamation(claim, map[string]*Session{"dlg_target": runtime}); err != nil {
		t.Fatalf("CompleteRuntimeReclamation: %v", err)
	}
	after := readDelegateControllerFile(t, path)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("process-only reclamation appended a durable event:\n before %q\n after  %q", before, after)
	}
	afterAggregate := c.durable["dlg_target"]
	if !reflect.DeepEqual(beforeAggregate, afterAggregate) {
		t.Fatalf("reclamation changed stable aggregate:\n before %#v\n after  %#v", beforeAggregate, afterAggregate)
	}
}

// TestCapacityReclaim_IsResidencyOnly pins the unified capacity policy: a
// max_retained_terminal admission reclaims capacity by unloading the resident
// runtime, not by terminating the delegate. The runtime is unhooked and its
// exact live pointer cleared, the durable aggregate stays idle and resumable,
// no SessionEnd hook runs, no session_closed boundary is emitted, and the
// session is left in its non-closed state.
func TestCapacityReclaim_IsResidencyOnly(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	c.maxRetainedTerminal = 1

	runtime := newQueuePersistTestSession(t, t.TempDir())
	seedDelegateReclaimRuntimeSession(t, c, "dlg_old", "", time.Unix(5, 0).UTC(), false, false, runtime)

	root := newQueuePersistTestSession(t, t.TempDir())
	root.delegateController = c
	c.rootRuntime = root

	marker := installSessionEndMarkerHook(t, runtime)

	collected := make(chan []events.SessionEvent, 1)
	go func() {
		var kinds []events.SessionEvent
		for ev := range runtime.Events() {
			kinds = append(kinds, ev)
		}
		collected <- kinds
	}()

	if err := root.reclaimDelegateRuntimeCapacity(1); err != nil {
		t.Fatalf("reclaimDelegateRuntimeCapacity: %v", err)
	}

	// The resident runtime is unloaded from memory: the exact live pointer is
	// cleared and the claim is settled.
	c.mu.Lock()
	live := c.live["dlg_old"]
	fenced := c.reclaiming["dlg_old"] != 0
	aggregate := c.durable["dlg_old"]
	c.mu.Unlock()
	if live != nil && live.runtime != nil {
		t.Fatalf("capacity reclamation left the resident runtime published: %p", live.runtime)
	}
	if fenced {
		t.Fatal("capacity reclamation left its claim fence installed")
	}

	// Durable delegate state survives as idle and resumable.
	if aggregate == nil || aggregate.Phase != delegatestore.PhaseIdle || !aggregate.Resumable {
		t.Fatalf("reclaimed delegate durable state = %+v, want idle and resumable", aggregate)
	}

	// No terminal effects: no session_closed boundary, no SessionEnd hook, and
	// the session is not closed.
	kinds := <-collected
	if n := countKind(kinds, events.EventSessionEnd); n != 0 {
		t.Fatalf("residency-only reclamation emitted %d session end event(s): %v", n, kinds)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("residency-only reclamation ran the SessionEnd hook")
	}
	if got := runtime.State(); got == SessionClosed {
		t.Fatal("residency-only reclamation closed the session")
	}
	// The teardown pass is spent, proving the release really ran rather than
	// being skipped.
	if err := runtime.releaseRuntime(context.Background(), closeOptions{}, releaseRetirement); !errors.Is(err, errRetirementTeardownSpent) {
		t.Fatalf("runtime teardown after reclamation = %v, want errRetirementTeardownSpent", err)
	}
}

// TestCapacityReclaim_KeepsDelegateResumable proves the released delegate is
// still drivable: a delegate_send after capacity reclamation cold-restores a
// fresh runtime and completes the follow-up turn.
func TestCapacityReclaim_KeepsDelegateResumable(t *testing.T) {
	t.Parallel()
	root, tree, _ := newRetirementDelegateController(t)
	defer root.Close()
	d := retirementIdleDelegate(t, root)
	original := tree.residentDelegateRuntime(d.DelegateID)
	if original == nil {
		t.Fatal("fixture: delegate has no resident runtime")
	}

	tree.maxRetainedTerminal = 1
	if err := root.reclaimDelegateRuntimeCapacity(1); err != nil {
		t.Fatalf("reclaimDelegateRuntimeCapacity: %v", err)
	}
	if got := tree.residentDelegateRuntime(d.DelegateID); got != nil {
		t.Fatalf("capacity reclamation kept runtime %p resident", got)
	}
	if got := root.subagents.get(d.ChildSessionID); got != nil {
		t.Fatal("capacity reclamation left the released runtime in the root manager")
	}

	root.client.Register(newFakeAdapter("openai", func(llm.Request) llm.Response {
		return agenttest.FinalResponse("resumed-after-reclaim")
	}))
	outcome := (delegateRuntime{owner: root}).send(context.Background(), d.DelegateID, "followup-after-reclaim", 0)
	if outcome.result.Err != nil {
		t.Fatalf("delegate_send after capacity reclamation: %v", outcome.result.Err)
	}
	restored := tree.residentDelegateRuntime(d.DelegateID)
	if restored == nil || restored == original {
		t.Fatalf("delegate_send runtime = %p, want a fresh cold-restored runtime distinct from %p", restored, original)
	}
}

// TestCapacityReclaim_RefusesSharedTaskStoreOwner: residency-only release keeps
// every member resumable, so a subtree owning a shared task store must be
// refused exactly as the idle release refuses it. The owner stays resident and
// admission fails loudly instead of stranding the resolver's next restore.
func TestCapacityReclaim_RefusesSharedTaskStoreOwner(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 8, 4)
	c.maxRetainedTerminal = 1
	seedDelegateReclaimRuntime(t, c, "dlg_owner", "", time.Unix(10, 0).UTC(), false, false)
	seedDelegateReclaimRuntime(t, c, "dlg_child", "dlg_owner", time.Unix(5, 0).UTC(), false, false)
	c.mu.Lock()
	c.durable["dlg_child"].Descriptor.SharedTaskStoreOwnerSessionID = c.durable["dlg_owner"].Descriptor.ChildSessionID
	c.mu.Unlock()

	if _, err := c.ClaimRuntimeReclamation(1); err == nil {
		t.Fatal("capacity reclamation claimed a subtree owning a shared task store")
	}
	c.mu.Lock()
	ownerRuntime := c.live["dlg_owner"].runtime
	c.mu.Unlock()
	if ownerRuntime == nil {
		t.Fatal("refused claim released the shared task store owner's runtime")
	}
}

// TestDelegateAttentionRestore_HoldsOffIdleReleaseMidWake pins the one window
// a grace timer can reap a runtime the attention wake is about to use: a cold
// restoration installs the runtime with no generation advance, so until the
// reservation commits the runtime reads as plain terminal-idle to the release
// claims. The wake pass must hold the delegate off ClaimIdleRuntimeRelease for
// the whole restore-to-decision span — a claim landing first commits the
// reservation against a husk and the wake retry pays a second cold restore —
// and must release the hold at pass exit, declined or not, so a declined wake
// leaves the restored runtime reapable instead of pinned warm forever.
func TestDelegateAttentionRestore_HoldsOffIdleReleaseMidWake(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	adapter := &fakeAdapter{name: "openai"}
	client := llm.NewClient()
	client.Register(adapter)
	profile := withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2"))
	fake := agenttest.NewFakeClock()
	var wakeHook func(delegateID string, restored *subagent)
	sess, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(workspace), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
		ForceRealIO:      true,
		clock:            fake,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			sandboxProber:       bwrapCapableProber(workspace),
			afterDelegateAttentionRestore: func(delegateID string, restored *subagent) {
				if wakeHook != nil {
					wakeHook(delegateID, restored)
				}
			},
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)

	res := sess.createDelegate(context.Background(), delegateArgs{Task: "idle sentinel"})
	if res.Err != nil {
		t.Fatalf("createDelegate: %v (status=%s reason=%s)", res.Err, res.Status, res.Reason)
	}
	sub := sess.subagents.get(res.ChildSessionID)
	if sub == nil {
		t.Fatalf("delegate missing from manager: %+v", res)
	}
	sub.mu.Lock()
	done := sub.done
	sub.mu.Unlock()
	select {
	case <-done:
	case <-time.After(idleReleaseFirstGenerationTripwire):
		t.Fatal("delegate runner did not finish")
	}
	runtime := sub.sess
	if !runtime.releaseIdleRuntimeAfterFinalize() {
		t.Fatal("fixture: idle release refused; setup broken")
	}
	tree := sess.delegateController
	if _, err := tree.openDelegateAttention(res.DelegateID, "delegate:mid-wake-sentinel"); err != nil {
		t.Fatalf("open delegate attention: %v", err)
	}

	hookFired := false
	var restoredSub *subagent
	wakeHook = func(delegateID string, restored *subagent) {
		hookFired = true
		restoredSub = restored
		if delegateID != res.DelegateID {
			t.Errorf("wake pass restored %q, want %q", delegateID, res.DelegateID)
		}
		// The mid-wake claim must refuse: the wake pass owns this runtime
		// until it reserves or declines.
		claim, _, err := tree.ClaimIdleRuntimeRelease(res.DelegateID)
		if err != nil {
			t.Fatalf("claim during attention wake: %v", err)
		}
		if claim != nil {
			_ = tree.AbortRuntimeReclamation(claim)
			t.Fatalf("idle release claimed a runtime mid attention wake; the pass must hold the delegate until the wake decides")
		}
		// Decline the drive so the pass exits without a reservation; the
		// pending attention stays durable for the wake retry to re-drive.
		restored.mu.Lock()
		restored.running = true
		restored.mu.Unlock()
		// A second, overlapping wake pass selects the same delegate: holds
		// must count, so this pass's exit cannot drop the other pass's hold.
		tree.mu.Lock()
		tree.holdAttentionRestoreLocked(res.DelegateID)
		tree.mu.Unlock()
	}
	sess.drivePendingDelegateAttention()
	if !hookFired {
		t.Fatal("wake pass restored nothing; fixture setup broken")
	}
	if restoredSub == nil {
		t.Fatal("wake pass reported no restored subagent")
	}
	restoredSub.mu.Lock()
	restoredSub.running = false
	restoredSub.mu.Unlock()

	// This pass exited, but the overlapping pass still holds the delegate:
	// the claim must keep refusing.
	claim, _, err := tree.ClaimIdleRuntimeRelease(res.DelegateID)
	if err != nil {
		t.Fatalf("claim while an overlapping wake pass still holds: %v", err)
	}
	if claim != nil {
		_ = tree.AbortRuntimeReclamation(claim)
		t.Fatal("a pass exit dropped an overlapping pass's hold; holds must count")
	}
	// The overlapping pass finishes: its release reopens the claim window,
	// so the restored runtime is plain terminal-idle again and the claim
	// succeeds; the abort hands residency straight back.
	tree.releaseAttentionRestoreHold(res.DelegateID)
	claim, _, err = tree.ClaimIdleRuntimeRelease(res.DelegateID)
	if err != nil {
		t.Fatalf("claim after the last overlapping pass exited: %v", err)
	}
	if claim == nil {
		t.Fatal("released holds left the delegate unclaimable; the last pass's exit must reopen the claim window")
	}
	_ = tree.AbortRuntimeReclamation(claim)
}

// TestDelegateAttentionRestoreHold_RefusesSubtreeBeforeLiveEntry: a held
// delegate with no live entry yet — a cold restore mid-install, before the
// runtime publishes — must still refuse reclamation of any subtree
// containing it, so the restored parent a chain restore is still using
// cannot be swept by a grace timer while the child install is in flight.
func TestDelegateAttentionRestoreHold_RefusesSubtreeBeforeLiveEntry(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	seedDelegateControllerIdle(t, c, "dlg_parent", "")
	seedDelegateControllerIdle(t, c, "dlg_child", "dlg_parent")
	// The child's generation must run under a live parent, so interleave:
	// start the parent, finish the child, then finish the parent.
	parentReservation, err := c.ReserveStart(rootDelegateActor("root-session"), "dlg_parent")
	if err != nil {
		t.Fatalf("reserve parent start: %v", err)
	}
	parentStarted, err := c.CommitStart(parentReservation)
	if err != nil {
		t.Fatalf("commit parent start: %v", err)
	}
	if err := c.AttachRuntime(parentStarted.lease, &Session{}); err != nil {
		t.Fatalf("attach parent runtime: %v", err)
	}
	if _, err := c.AdmitStartInput(parentStarted.lease, func() error { return nil }); err != nil {
		t.Fatalf("admit parent input: %v", err)
	}
	finishHarnessDelegateGeneration(t, c, delegateActor{lease: &parentStarted.lease}, "dlg_child")
	if _, err := c.FinishGeneration(parentStarted.lease, delegateFinish{outcome: delegatestore.OutcomeCompleted, reason: "fixture"}); err != nil {
		t.Fatalf("finish parent generation: %v", err)
	}
	// The parent is now genuinely resident terminal-idle: one finished
	// generation, a published runtime, no run binding. The harness finishes
	// leave the terminal-packet deliveries unaccepted; abort them so the
	// fixture is plain idle. The child is mid cold restore: its durable
	// generation finished terminal-idle, and its previous runtime was
	// released — the pre-install span, before the restored runtime publishes
	// to the live map.
	c.mu.Lock()
	tokens := make([]delegateDeliveryToken, 0, len(c.deliveries))
	for _, receipt := range c.deliveries {
		tokens = append(tokens, receipt.token)
	}
	c.mu.Unlock()
	for _, token := range tokens {
		if _, err := c.CompleteDelivery(token, false); err != nil {
			t.Fatalf("abort harness delivery: %v", err)
		}
	}
	c.mu.Lock()
	c.live["dlg_child"] = nil
	// The harness has no parent pump to consume the terminal-packet
	// delivery admissions its direct FinishGeneration calls create; drop
	// them to simulate the delivered state.
	c.deliveryClaims = nil
	c.mu.Unlock()
	c.mu.Lock()
	c.holdAttentionRestoreLocked("dlg_child")
	c.mu.Unlock()
	defer c.releaseAttentionRestoreHold("dlg_child")
	claim, _, err := c.ClaimIdleRuntimeRelease("dlg_parent")
	if err != nil {
		t.Fatalf("claim parent subtree with held child: %v", err)
	}
	if claim != nil {
		_ = c.AbortRuntimeReclamation(claim)
		t.Fatal("claim swept a subtree whose member is held mid cold restore; the hold must refuse before the live-entry check")
	}
}

// TestDelegateAttentionRestoreHold_ExcludedFromReclamationCapacity pins the
// held check inside isResidentTerminalRuntimeLocked on the capacity path: a
// held delegate must be excluded from BOTH the resident count and the claim's
// candidates. If it were counted but not claimable, needed would demand one
// more slot than the claimable candidates cover, and the admission would fail
// with a capacity refusal produced solely by the held entry — spurious,
// because the one free candidate satisfies the truthful requirement exactly.
func TestDelegateAttentionRestoreHold_ExcludedFromReclamationCapacity(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	c.maxRetainedTerminal = 2
	held := seedDelegateReclaimRuntime(t, c, "dlg_held", "", time.Unix(5, 0).UTC(), false, false)
	seedDelegateReclaimRuntime(t, c, "dlg_free", "", time.Unix(10, 0).UTC(), false, false)
	c.mu.Lock()
	c.holdAttentionRestoreLocked("dlg_held")
	c.mu.Unlock()
	defer c.releaseAttentionRestoreHold("dlg_held")

	// required == maxRetainedTerminal is the boundary: the truthful resident
	// count — dlg_free alone — requires exactly the one claimable slot, so the
	// claim must succeed; counting the held delegate too would demand two and
	// refuse where one free candidate already covers the need.
	claim, err := c.ClaimRuntimeReclamation(2)
	if err != nil {
		t.Fatalf("ClaimRuntimeReclamation with a held resident: %v", err)
	}
	if claim == nil {
		t.Fatal("ClaimRuntimeReclamation declined with a held resident; the held delegate must not inflate the capacity requirement")
	}
	if got := reclamationDelegateIDs(claim); !reflect.DeepEqual(got, []string{"dlg_free"}) {
		t.Fatalf("claimed runtimes = %v, want exactly dlg_free; a held delegate is neither capacity nor a candidate", got)
	}
	c.mu.Lock()
	heldRuntime := c.live["dlg_held"].runtime
	_, heldFenced := c.reclaiming["dlg_held"]
	c.mu.Unlock()
	if heldRuntime != held {
		t.Fatalf("held delegate's runtime was claimed or cleared: got %p, want %p", heldRuntime, held)
	}
	if heldFenced {
		t.Fatal("claim fenced the held delegate's runtime; a held delegate must not be claimed")
	}
	_ = c.AbortRuntimeReclamation(claim)
}

// finishHarnessDelegateGeneration drives one harness delegate through a
// completed generation — reserve, commit, attach, admit, finish — leaving it
// durable terminal-idle with a published live runtime.
func finishHarnessDelegateGeneration(t *testing.T, c *delegateTreeController, actor delegateActor, id string) {
	t.Helper()
	lease := startHarnessDelegateGeneration(t, c, actor, id, &Session{})
	if _, err := c.FinishGeneration(lease, delegateFinish{outcome: delegatestore.OutcomeCompleted, reason: "fixture"}); err != nil {
		t.Fatalf("finish %s generation: %v", id, err)
	}
}

// TestDelegateRuntimeReclaim_CarriedSteerDoesNotPinASettledSubtree pins the
// difference between the two kinds of pending steering admission.
//
// An ordinary admission means a live generation still owes work, and a subtree
// holding one is not quiescent. An admission carried across a covering stop
// means something quite different: its generation is over, and it is a parcel
// held for a successor that in the normal case never runs -- stopping a delegate
// is usually terminal, and once resumability is closed a successor is
// impossible. Treating that parcel as pending work pins the runtime, and
// because claimableRuntimeSubtreeLocked bails for the whole subtree on one
// member, it pins every sibling too. Each stopped-and-forgotten delegate would
// then burn a maxRetainedTerminal slot for the life of the process.
func TestDelegateRuntimeReclaim_CarriedSteerDoesNotPinASettledSubtree(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 8, 4)
	c.maxRetainedTerminal = 1
	settled := seedDelegateReclaimRuntime(t, c, "dlg_settled", "", time.Unix(10, 0).UTC(), false, false)

	// Exactly what CompleteSteerPersistence records on the stop-fenced path.
	c.mu.Lock()
	c.live["dlg_settled"].pendingSteers = []delegateSteeringAdmission{{
		entryID:                 "ent_carried",
		carriesAcrossGeneration: true,
	}}
	c.mu.Unlock()

	claim, err := c.ClaimRuntimeReclamation(1)
	if err != nil {
		t.Fatalf("ClaimRuntimeReclamation with a carried steer held: %v", err)
	}
	if claim == nil || !reflect.DeepEqual(reclamationDelegateIDs(claim), []string{"dlg_settled"}) {
		t.Fatalf("claimed runtimes = %#v, want dlg_settled reclaimable despite the carried admission", claim)
	}
	if got := claim.entries[0].runtime; got != settled {
		t.Fatalf("claimed runtime = %p, want the settled runtime %p", got, settled)
	}
}

// An ORDINARY pending admission still pins its subtree: that one is a live
// generation's unfinished work, and reclaiming its runtime would drop it.
func TestDelegateRuntimeReclaim_OrdinaryPendingSteerStillPinsTheSubtree(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 8, 4)
	c.maxRetainedTerminal = 1
	seedDelegateReclaimRuntime(t, c, "dlg_busy", "", time.Unix(10, 0).UTC(), false, false)

	c.mu.Lock()
	c.live["dlg_busy"].pendingSteers = []delegateSteeringAdmission{{entryID: "ent_live"}}
	c.mu.Unlock()

	if _, err := c.ClaimRuntimeReclamation(1); err == nil {
		t.Fatal("a subtree owing live steering work was reclaimed")
	}
}

// Whether a runtime reclamation completes or aborts, the durable delegate
// history is unchanged by it, a later stop and reconcile keep both delegates,
// and a restart restores exactly that durable state with no process-only
// reclamation bookkeeping.
func TestReclamationCompletedOrAbortedLeavesDurableHistoryAcrossStopAndRestart(t *testing.T) {
	for _, tc := range []struct {
		name     string
		complete bool
	}{
		{"complete", true},
		{"abort", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			controller, path := newDelegateControllerTestHarness(t, 4, 2)
			controller.maxRetainedTerminal = 2
			seedDelegateReclaimRuntime(t, controller, "dlg_closed", "", time.Unix(10, 0).UTC(), true, true)
			seedDelegateReclaimRuntime(t, controller, "dlg_idle", "", time.Unix(20, 0).UTC(), true, false)
			seeded, err := json.Marshal(controller.durable)
			if err != nil {
				t.Fatalf("marshal seeded state: %v", err)
			}

			claim, err := controller.ClaimRuntimeReclamation(1)
			if err != nil {
				t.Fatalf("ClaimRuntimeReclamation: %v", err)
			}
			if tc.complete {
				closed := make(map[string]*Session, len(claim.entries))
				for _, entry := range claim.entries {
					closed[entry.delegateID] = entry.runtime
				}
				if err := controller.CompleteRuntimeReclamation(claim, closed); err != nil {
					t.Fatalf("CompleteRuntimeReclamation: %v", err)
				}
			} else if err := controller.AbortRuntimeReclamation(claim); err != nil {
				t.Fatalf("AbortRuntimeReclamation: %v", err)
			}
			afterReclaim, err := json.Marshal(controller.durable)
			if err != nil {
				t.Fatalf("marshal post-reclamation state: %v", err)
			}
			if !bytes.Equal(seeded, afterReclaim) {
				t.Fatalf("reclamation changed durable state:\n seeded=%s\n after=%s", seeded, afterReclaim)
			}

			if _, _, _, err := controller.StopSubtree(rootDelegateActor("root-session"), "dlg_idle"); err != nil {
				t.Fatalf("StopSubtree: %v", err)
			}
			if _, err := controller.Reconcile(emptyDelegateReconcileEvidence(controller)); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			before, err := json.Marshal(controller.durable)
			if err != nil {
				t.Fatalf("marshal pre-restart state: %v", err)
			}
			restarted := reopenDelegateController(t, controller, path)
			after, err := json.Marshal(restarted.durable)
			if err != nil {
				t.Fatalf("marshal restarted state: %v", err)
			}
			if !bytes.Equal(before, after) {
				t.Fatalf("restart changed durable state:\n before=%s\n after=%s", before, after)
			}
			if len(restarted.live) != 0 || len(restarted.reclamations) != 0 || len(restarted.reclaiming) != 0 {
				t.Fatalf("restart retained process-only reclamation state: live=%#v claims=%#v reclaiming=%#v", restarted.live, restarted.reclamations, restarted.reclaiming)
			}
			if len(restarted.durable) != 2 {
				t.Fatalf("reclamation deleted stable history: %#v", restarted.durable)
			}
		})
	}
}
