package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func TestDelegateWorktree_LiveGuardUsesDelegateState(t *testing.T) {
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLane(t)
	aggregate := delegateAggregateSnapshot(t, r.s.delegateController, id)

	handles := r.s.liveWorkUnder(lanePath)
	wantHandle := aggregate.Descriptor.ChildSessionID + subagentRetainedIdleLabel
	if !reflect.DeepEqual(handles, []string{wantHandle}) {
		t.Fatalf("stable live-work handles = %v, want [%q] without a delegate JobRecord; aggregate=%#v", handles, wantHandle, aggregate)
	}
	plan, ok := r.s.retainedIdleDisposal(lanePath, handles)
	if !ok || !reflect.DeepEqual(plan.StableDelegateIDs, []string{id}) || len(plan.SharedChildIDs) != 0 {
		t.Fatalf("stable retained-idle resolution = (%+v, %t), want ([%s], true)", plan, ok, id)
	}
}

func TestDelegateWorktree_RootCloseCleansEligibleScratch(t *testing.T) {
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLane(t)

	r.s.Close()

	if laneWorktreePresent(lanePath) {
		t.Fatalf("root close retained eligible stable isolation lane %s", lanePath)
	}
	aggregate := delegateAggregateSnapshot(t, r.s.delegateController, id)
	if aggregate.Resumable || aggregate.Phase != delegatestore.PhaseClosed || aggregate.NotResumableReason != stableWorktreeDisposalReason {
		t.Fatalf("root-close aggregate = %#v, want closed with %q", aggregate, stableWorktreeDisposalReason)
	}
}

// TestDelegateWorktree_DisposeGateCatchesReceiverRoutedWatch covers
// issue #695: a stable-receiver watch (the observer-sidecar class, #655)
// synthesizes send.To as the stableWatchReceiverTarget sentinel, never the
// delegate ID, so the dispose gate's plain send.To/ResolvedSendTo comparison
// against id misses it. The gate must also catch a watch whose receiver
// identity (receiverSessionID/receiverDelegateID) names the delegate being
// disposed.
func TestDelegateWorktree_DisposeGateCatchesReceiverRoutedWatch(t *testing.T) {
	r := newWorktreeRepo(t)
	id, _, _ := r.seedStableIsolationLane(t)

	childSessionID := "child-" + id
	key := watchKey{
		VisibleSessionID:   r.s.id,
		Target:             "job_source",
		SendTo:             stableWatchReceiverTarget,
		ReceiverSessionID:  childSessionID,
		ReceiverDelegateID: id,
	}
	cfg := &watchConfig{
		watchID:            "w1",
		target:             "job_source",
		send:               &watchSendArgs{To: stableWatchReceiverTarget},
		receiverSessionID:  childSessionID,
		receiverDelegateID: id,
		stableReceiver:     true,
	}
	r.s.jobManager.mu.Lock()
	r.s.jobManager.watches[key] = cfg
	r.s.jobManager.mu.Unlock()

	_, err := r.s.worktreeDispose(context.Background(), id, false, false)
	if err == nil {
		t.Fatal("expected dispose to be refused while a receiver-routed watch targets the delegate, got success")
	}
	// The watch is still registered: a refusal must not clear another
	// component's watch registration as a side effect.
	r.s.jobManager.mu.Lock()
	_, stillArmed := r.s.jobManager.watches[key]
	r.s.jobManager.mu.Unlock()
	if !stillArmed {
		t.Fatal("watch-gate refusal dropped the watch registration it refused on")
	}
	// The watch is the only blocker: with it cleared, the same dispose
	// succeeds. That is what makes this the watch gate's refusal and not some
	// other refusal that also leaves the lane in place.
	r.s.jobManager.mu.Lock()
	delete(r.s.jobManager.watches, key)
	r.s.jobManager.mu.Unlock()
	if _, err := r.s.worktreeDispose(context.Background(), id, false, false); err != nil {
		t.Fatalf("dispose after clearing the watch = %v, want success", err)
	}
}

func TestDelegateWorktree_ExplicitDisposalPreservesDirtyAndD0Checks(t *testing.T) {
	t.Run("dirty", func(t *testing.T) {
		r := newWorktreeRepo(t)
		id, lanePath, _ := r.seedStableIsolationLane(t)
		if err := os.WriteFile(filepath.Join(lanePath, "dirty"), []byte("preserve"), 0o600); err != nil {
			t.Fatal(err)
		}

		if _, err := r.s.worktreeDispose(context.Background(), id, false, false); err == nil {
			t.Fatal("dirty stable disposal succeeded, want dirty refusal")
		}
		assertStableWorktreeResumable(t, r.s.delegateController, id, true)
		if !laneWorktreePresent(lanePath) {
			t.Fatal("dirty refusal destroyed stable lane")
		}
		// The uncommitted file is still there and still uncommitted: the
		// refusal preserved the work rather than discarding it.
		if _, statErr := os.Stat(filepath.Join(lanePath, "dirty")); statErr != nil {
			t.Fatalf("dirty refusal removed the uncommitted file: %v", statErr)
		}
		if status := wtGit(t, lanePath, "status", "--porcelain"); !strings.Contains(status, "dirty") {
			t.Fatalf("dirty refusal changed the lane's git status: %q", status)
		}
	})

	t.Run("unmerged", func(t *testing.T) {
		r := newWorktreeRepo(t)
		id, lanePath, _ := r.seedStableIsolationLane(t)
		commitStableLaneChange(t, lanePath)

		tipBefore := strings.TrimSpace(wtGit(t, lanePath, "rev-parse", "HEAD"))
		if _, err := r.s.worktreeDispose(context.Background(), id, false, false); err == nil {
			t.Fatal("unmerged stable disposal succeeded, want D0 refusal")
		}
		assertStableWorktreeResumable(t, r.s.delegateController, id, true)
		if !laneWorktreePresent(lanePath) {
			t.Fatal("D0 refusal destroyed stable lane")
		}
		// The D0 refusal is about the unmerged tip: the commit must survive at
		// the same SHA, not be discarded or rewritten.
		if tipAfter := strings.TrimSpace(wtGit(t, lanePath, "rev-parse", "HEAD")); tipAfter != tipBefore {
			t.Fatalf("D0 refusal moved the lane tip: got %s, want %s", tipAfter, tipBefore)
		}
	})
}

func TestDelegateWorktree_ForcePreservesLockProvenanceAndEvidence(t *testing.T) {
	t.Run("foreign lock still refuses", func(t *testing.T) {
		r := newWorktreeRepo(t)
		id, lanePath, _ := r.seedStableIsolationLane(t)
		wtGit(t, r.mainRoot, "worktree", "unlock", lanePath)
		wtGit(t, r.mainRoot, "worktree", "lock", "--reason", "foreign-owner", lanePath)

		if _, err := r.s.worktreeDispose(context.Background(), id, true, true); err == nil {
			t.Fatal("forced foreign-lock disposal succeeded, want provenance refusal")
		}
		assertStableWorktreeResumable(t, r.s.delegateController, id, true)
		if !laneWorktreePresent(lanePath) {
			t.Fatal("force bypassed foreign lock provenance")
		}
		// Force must not release a lock it does not own: this lane is still
		// locked, with exactly the reason the other owner set. Resolve the
		// entry for lanePath itself, so a lock held by some other worktree
		// cannot stand in for this one.
		porcelain := worktree.ParsePorcelain(wtGit(t, r.mainRoot, "worktree", "list", "--porcelain"))
		locked, reason := lockStateFromPorcelain(porcelain, lanePath)
		if !locked || reason != "foreign-owner" {
			t.Fatalf("lane lock after forced refusal = (locked=%t, reason=%q), want (true, %q)", locked, reason, "foreign-owner")
		}
	})

	t.Run("owned changed lane closes with evidence", func(t *testing.T) {
		r := newWorktreeRepo(t)
		id, lanePath, _ := r.seedStableIsolationLane(t)
		commitStableLaneChange(t, lanePath)

		result, err := r.s.worktreeDispose(context.Background(), id, true, false)
		if err != nil {
			t.Fatalf("forced stable disposal: %v", err)
		}
		if result.DelegateID != id || result.LanePath != lanePath || result.Branch != id {
			t.Fatalf("forced stable disposal evidence = %#v", result)
		}
		if laneWorktreePresent(lanePath) {
			t.Fatal("forced owned stable lane was not removed")
		}
		assertStableWorktreeResumable(t, r.s.delegateController, id, false)
	})
}

func TestDelegateWorktree_ResumabilityClosureFsyncPrecedesDestruction(t *testing.T) {
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLane(t)
	closureVisible := false
	r.s.worktreeDisposeBeforeRemove = func(string) {
		events, err := r.s.delegateController.store.Load()
		if err != nil {
			t.Fatalf("load stable store at destruction boundary: %v", err)
		}
		for _, event := range events {
			if event.DelegateID == id && event.ResumabilityClosed != nil && event.ResumabilityClosed.Reason == stableWorktreeDisposalReason {
				closureVisible = true
			}
		}
	}

	if _, err := r.s.worktreeDispose(context.Background(), id, false, false); err != nil {
		t.Fatalf("stable disposal: %v", err)
	}
	if !closureVisible {
		t.Fatal("worktree destruction began before the resumability closure was durably readable")
	}
	if laneWorktreePresent(lanePath) {
		t.Fatal("stable disposal left collectible lane")
	}
}

func TestDelegateWorktree_ClosureAppendFailureDestroysNothing(t *testing.T) {
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLane(t)
	before := wtGit(t, r.mainRoot, "worktree", "list", "--porcelain")
	if err := r.s.delegateController.store.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := r.s.worktreeDispose(context.Background(), id, false, false); !errors.Is(err, delegatestore.ErrStoreClosed) {
		t.Fatalf("closure append failure = %v, want durable-store error", err)
	}
	if after := wtGit(t, r.mainRoot, "worktree", "list", "--porcelain"); after != before {
		t.Fatalf("append failure changed worktree registry:\n before %q\n after  %q", before, after)
	}
	assertStableWorktreeResumable(t, r.s.delegateController, id, true)
	if !laneWorktreePresent(lanePath) || !r.branchExists(t, id) {
		t.Fatal("append failure destroyed the lane or branch")
	}
}

func TestDelegateWorktree_ClosureRejectsDurableRunningDescendantWithoutRuntimeClaims(t *testing.T) {
	r := newWorktreeRepo(t)
	parentID, lanePath, _ := r.seedStableIsolationLane(t)
	childID := "dlg_running_descendant"
	seedDelegateControllerRunning(t, r.s.delegateController, childID, parentID)
	r.s.delegateController.mu.Lock()
	delete(r.s.delegateController.live, childID)
	r.s.delegateController.mu.Unlock()

	before, err := r.s.delegateController.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, err = r.s.delegateController.closeStableWorktreeResumability(r.s, parentID, stableWorktreeDisposalReason, false)
	if !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("parent closure with durable running descendant = %v, want target busy", err)
	}
	after, loadErr := r.s.delegateController.store.Load()
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	if len(after) != len(before) {
		t.Fatalf("parent closure appended %d event(s) while descendant ran", len(after)-len(before))
	}
	assertStableWorktreeResumable(t, r.s.delegateController, parentID, true)
	if !laneWorktreePresent(lanePath) {
		t.Fatal("parent lane was destroyed while its durable descendant ran")
	}
}

func TestDelegateWorktree_DisposeAlreadyClosedLanePreservesReason(t *testing.T) {
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLane(t)
	const originalReason = "turn_budget_exhausted"
	closeStableWorktreeForTest(t, r.s, id, originalReason)

	result, err := r.s.worktreeDispose(context.Background(), id, false, false)
	if err != nil {
		t.Fatalf("dispose already-closed stable lane: %v", err)
	}
	if result.AlreadyDisposed {
		t.Fatalf("first physical disposal reported already disposed: %#v", result)
	}
	if laneWorktreePresent(lanePath) {
		t.Fatal("clean permanently closed lane was not removed")
	}
	aggregate := delegateAggregateSnapshot(t, r.s.delegateController, id)
	if aggregate.Resumable || aggregate.NotResumableReason != originalReason {
		t.Fatalf("physical disposal changed permanent closure = %#v, want %q", aggregate, originalReason)
	}
	eventsLog, err := r.s.delegateController.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	closures := 0
	for _, event := range eventsLog {
		if event.DelegateID == id && event.ResumabilityClosed != nil {
			closures++
			if event.ResumabilityClosed.Reason != originalReason {
				t.Fatalf("replacement closure reason = %q, want %q", event.ResumabilityClosed.Reason, originalReason)
			}
		}
	}
	if closures != 1 {
		t.Fatalf("resumability closure events = %d, want original event only", closures)
	}
}

func TestDelegateWorktree_AlreadyClosedHalfRemovedCleanupRejectsDurableRunningDescendant(t *testing.T) {
	r := newWorktreeRepo(t)
	parentID, lanePath, _ := r.seedStableIsolationLane(t)
	closeStableWorktreeForTest(t, r.s, parentID, stableWorktreeDisposalReason)
	wtGit(t, r.mainRoot, "worktree", "unlock", lanePath)
	wtGit(t, r.mainRoot, "worktree", "remove", lanePath)
	if laneWorktreePresent(lanePath) {
		t.Fatal("half-removed fixture retained its worktree")
	}
	childID := "dlg_half_removed_running_descendant"
	seedDelegateControllerRunning(t, r.s.delegateController, childID, parentID)
	r.s.delegateController.mu.Lock()
	delete(r.s.delegateController.live, childID)
	r.s.delegateController.mu.Unlock()

	result, err := r.s.worktreeDispose(context.Background(), parentID, false, false)
	if err == nil {
		t.Errorf("already-closed half-removed cleanup with durable running descendant = %#v, want refusal", result)
	}
	if !r.branchExists(t, parentID) {
		t.Error("already-closed half-removed cleanup deleted the branch while a durable descendant ran")
	}
	if _, sidecarErr := worktree.ReadSidecar(metaDirForLane(lanePath), parentID); sidecarErr != nil {
		t.Errorf("already-closed half-removed cleanup deleted the sidecar while a durable descendant ran: %v", sidecarErr)
	}
}

func TestDelegateWorktree_AlreadyClosedLaneRevalidatesLateDurableRunningDescendant(t *testing.T) {
	r := newWorktreeRepo(t)
	parentID, lanePath, _ := r.seedStableIsolationLane(t)
	closeStableWorktreeForTest(t, r.s, parentID, stableWorktreeDisposalReason)
	childID := "dlg_late_running_descendant"
	injected := false
	scriptedGitRunner(r.s, func(args []string) (string, error, bool) {
		if !injected && scriptedArgs(args, statusArgv(lanePath)...) {
			injected = true
			seedDelegateControllerRunning(t, r.s.delegateController, childID, parentID)
			r.s.delegateController.mu.Lock()
			delete(r.s.delegateController.live, childID)
			r.s.delegateController.mu.Unlock()
		}
		return "", nil, false
	})

	result, err := r.s.worktreeDispose(context.Background(), parentID, false, false)
	if !injected {
		t.Fatal("late descendant fixture did not reach the post-snapshot validation boundary")
	}
	if err == nil {
		t.Errorf("already-closed cleanup after late durable admission = %#v, want refusal", result)
	}
	if !laneWorktreePresent(lanePath) {
		t.Error("already-closed cleanup destroyed the lane after late durable admission")
	}
	if !r.branchExists(t, parentID) {
		t.Error("already-closed cleanup deleted the branch after late durable admission")
	}
}

func TestDelegateWorktree_CleanupFailureReportsRetainedResidueWithoutReopen(t *testing.T) {
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLane(t)
	r.s.worktreeDisposeBeforeRemove = func(path string) {
		if err := os.WriteFile(filepath.Join(path, "late-dirty"), []byte("retain"), 0o600); err != nil {
			t.Fatalf("inject late dirty write: %v", err)
		}
	}

	result, err := r.s.worktreeDispose(context.Background(), id, false, false)
	if err != nil {
		t.Fatalf("late cleanup failure: %v", err)
	}
	if !strings.Contains(result.Message, "retained residue") {
		t.Fatalf("cleanup failure result = %#v, want retained-residue evidence", result)
	}
	if !laneWorktreePresent(lanePath) {
		t.Fatal("late dirty residue was destroyed")
	}
	aggregate := delegateAggregateSnapshot(t, r.s.delegateController, id)
	if aggregate.Resumable || aggregate.NotResumableReason != stableWorktreeDisposalReason {
		t.Fatalf("physical cleanup failure reopened stable aggregate: %#v", aggregate)
	}
	if err := worktree.DeleteSidecar(metaDirForLane(lanePath), id); err != nil {
		t.Fatalf("remove retained sidecar: %v", err)
	}
	retry, err := r.s.worktreeDispose(context.Background(), id, false, false)
	if err != nil {
		t.Fatalf("retry after sidecar loss: %v", err)
	}
	if !retry.AlreadyDisposed || !strings.Contains(retry.Message, "retained residue") {
		t.Fatalf("retry after sidecar loss = %#v, want honest retained-residue evidence", retry)
	}
	if !laneWorktreePresent(lanePath) {
		t.Fatal("retry after sidecar loss destroyed retained residue")
	}
}

func TestDelegateWorktree_DisposalAndRestartAreIdempotent(t *testing.T) {
	r := newWorktreeRepo(t)
	id, _, _ := r.seedStableIsolationLane(t)

	if _, err := r.s.worktreeDispose(context.Background(), id, false, false); err != nil {
		t.Fatalf("first disposal: %v", err)
	}
	second, err := r.s.worktreeDispose(context.Background(), id, false, false)
	if err != nil || !second.AlreadyDisposed {
		t.Fatalf("same-process repeat = (%#v, %v), want already disposed", second, err)
	}

	events, err := r.s.delegateController.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	restarted := reopenStableWorktreeController(t, r.s, events)
	r.s.delegateController = restarted
	third, err := r.s.worktreeDispose(context.Background(), id, false, false)
	if err != nil || !third.AlreadyDisposed {
		t.Fatalf("restart repeat = (%#v, %v), want already disposed", third, err)
	}
}

func TestDelegateWorktree_SandboxRestoreUsesDescriptorNotLegacyJob(t *testing.T) {
	descriptorDir := t.TempDir()
	fixture := newColdDelegateFixtureConfigured(t, "", func(descriptor *delegatestore.Descriptor) {
		descriptor.WorkingDir = descriptorDir
		descriptor.LocalEnvPolicy = "default"
	})
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()
	reservation, err := root.delegateController.ReserveStart(rootDelegateActor(root.id), fixture.delegateID)
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	started, err := root.delegateController.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	sub, restored, err := (delegateRuntime{owner: root}).restoreIdle(started)
	if err != nil {
		t.Fatalf("stable descriptor restore without delegate JobRecord: %v", err)
	}
	if !restored {
		t.Fatal("stable descriptor restore unexpectedly reused a resident child")
	}
	defer func() {
		sub.sess.discardRestoredCandidate()
		_, _ = root.delegateController.FailCommittedRestart(started.lease, delegatePermanentStartFailure(context.Canceled, "test_cleanup"))
	}()
	if got := sub.sess.currentEnv().WorkingDirectory(); got != descriptorDir {
		t.Fatalf("restored working directory = %q, want stable descriptor %q", got, descriptorDir)
	}
}

func (r *wtRepo) seedStableIsolationLane(t *testing.T) (delegateID, lanePath, baseSHA string) {
	return r.seedStableIsolationLaneOpts(t, "")
}

// seedStableIsolationLaneOpts seeds a finished stable delegate whose isolation
// lane is cut on branch ("" means the delegate id), so disposal-surface tests
// can drive a lane whose git branch differs from its directory name — the
// divergent-branch lifecycle canary shape.
func (r *wtRepo) seedStableIsolationLaneOpts(t *testing.T, branch string) (delegateID, lanePath, baseSHA string) {
	t.Helper()
	delegateID = r.s.delegateController.newDelegateID()
	lanePath, _, baseSHA, _, _, err := r.s.createDelegateWorktree(context.Background(), delegateID, branch)
	if err != nil {
		t.Fatalf("create stable delegate worktree: %v", err)
	}
	descriptor := delegatestore.Descriptor{
		ChildSessionID:   "child-" + delegateID,
		TranscriptRef:    encodeRef("", "child-"+delegateID),
		OwnerSessionID:   r.s.id,
		VisibleSessionID: r.s.id,
		Task:             "stable worktree fixture",
		AgentType:        "default",
		ToolNameCeiling:  []string{"communicate"},
		WorkingDir:       lanePath,
		LocalEnvPolicy:   "default",
		Isolation:        "worktree",
		Resumable:        true,
	}
	if branch != "" {
		descriptor.WorktreeBranch = branch
	}
	lease := delegateLease{delegateID: delegateID, generation: 1}
	r.s.delegateController.mu.Lock()
	_, err = r.s.delegateController.appendLocked(
		delegatestore.Event{
			Kind:       delegatestore.EventDelegateCreated,
			DelegateID: delegateID,
			Created:    &delegatestore.DelegateCreated{Descriptor: descriptor},
		},
		delegateControllerRunStartedEvent(delegateID, 1, delegatestore.TriggerInitial, time.Unix(10, 0).UTC()),
	)
	if err == nil {
		r.s.delegateController.live[delegateID] = &delegateLiveState{binding: &delegateRuntimeBinding{
			lease:  lease,
			cancel: func() {},
			ready:  true,
		}}
		r.s.delegateController.turnsInUse++
	}
	r.s.delegateController.mu.Unlock()
	if err != nil {
		t.Fatalf("seed stable delegate: %v", err)
	}
	plans, err := r.s.delegateController.FinishGeneration(lease, delegateFinish{
		outcome: delegatestore.OutcomeFailed,
		reason:  "fixture complete",
		endedAt: time.Unix(20, 0).UTC(),
	})
	if err != nil {
		t.Fatalf("finish stable delegate: %v", err)
	}
	for _, plan := range plans.deliveries {
		token, admitted, deliveryErr := r.s.delegateController.BeginDelivery(plan)
		if deliveryErr != nil || !admitted {
			t.Fatalf("begin fixture delivery: admitted=%t err=%v", admitted, deliveryErr)
		}
		if _, deliveryErr := r.s.delegateController.CompleteDelivery(token, true); deliveryErr != nil {
			t.Fatalf("acknowledge fixture delivery: %v", deliveryErr)
		}
	}
	return delegateID, lanePath, baseSHA
}

func closeStableWorktreeForTest(t *testing.T, owner *Session, id, reason string) {
	t.Helper()
	_, _, plans, err := owner.delegateController.closeStableWorktreeResumability(owner, id, reason, false)
	if err != nil {
		t.Fatalf("seed permanent resumability closure: %v", err)
	}
	owner.delegateController.emitDelegateUpdates(plans)
}

func assertStableWorktreeResumable(t *testing.T, controller *delegateTreeController, id string, want bool) {
	t.Helper()
	aggregate := delegateAggregateSnapshot(t, controller, id)
	if aggregate.Resumable != want {
		t.Fatalf("delegate %s resumable = %t, want %t (reason %q)", id, aggregate.Resumable, want, aggregate.NotResumableReason)
	}
	if !want && aggregate.NotResumableReason != stableWorktreeDisposalReason {
		t.Fatalf("delegate %s close reason = %q, want %q", id, aggregate.NotResumableReason, stableWorktreeDisposalReason)
	}
}

func commitStableLaneChange(t *testing.T, lanePath string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(lanePath, "change"), []byte("committed change"), 0o600); err != nil {
		t.Fatal(err)
	}
	wtGit(t, lanePath, "add", "change")
	wtGit(t, lanePath, "-c", "user.email=test@example.com", "-c", "user.name=Test", "commit", "-m", "lane change")
}

func reopenStableWorktreeController(t *testing.T, root *Session, events []delegatestore.Event) *delegateTreeController {
	t.Helper()
	path := filepath.Join(t.TempDir(), "delegates.jsonl")
	store, err := delegatestore.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	state, err := delegatestore.Fold(nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range events {
		events[i].Seq = 0
	}
	if _, _, err := store.AppendBatch(state, events); err != nil {
		t.Fatal(err)
	}
	controller, err := openDelegateTreeController(delegateTreeControllerConfig{
		store:         store,
		rootRuntime:   root,
		rootSessionID: root.id,
		stateDir:      root.stateDir,
		worktreeRoot:  filepath.Join(root.stateDir, "worktrees"),
	})
	if err != nil {
		t.Fatal(err)
	}
	return controller
}

func TestDelegateWorktree_HardenedGitFlagsSuppressHooksAndLFS(t *testing.T) {
	t.Parallel()
	cfg := worktreeTestSessionConfig()
	cfg.testOnly.minimalWorktreeToolRegistry = false
	r := newWorktreeRepoWithConfig(t, cfg, withSteps(func(llm.Request) llm.Response { return agenttest.FinalResponse("done") }))
	sentinel := seedPoisonousHookAndLFSRepo(t, r.mainRoot)

	result := r.s.createDelegate(context.Background(), delegateArgs{
		Task:      "inspect lane",
		Isolation: "worktree",
	})
	if result.Err != nil {
		t.Fatalf("createDelegate isolation=worktree with poisonous hook and required LFS: %v", result.Err)
	}
	if sub := r.s.getSub(result.ChildSessionID); sub != nil {
		<-sub.done
	}
	if _, statErr := os.Stat(sentinel); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("post-checkout hook executed during delegate worktree creation: sentinel stat=%v", statErr)
	}
	if result.Worktree == nil {
		t.Fatal("missing worktree report on spawn result")
	}
	if _, statErr := os.Stat(filepath.Join(result.Worktree.Path, "asset.bin")); statErr != nil {
		t.Fatalf("delegate worktree missing LFS-attributed file: %v", statErr)
	}
}

func TestDelegateWorktree_DirtyParentCheckoutNotice(t *testing.T) {
	t.Parallel()

	spawnAndInspect := func(t *testing.T, r *wtRepo, makeDirty bool, isolation string) (delegateResult, []string, string, bool, string, string) {
		t.Helper()
		if makeDirty {
			if err := os.WriteFile(filepath.Join(r.mainRoot, "README"), []byte("dirty modification\n"), 0o644); err != nil {
				t.Fatalf("modify README: %v", err)
			}
			if err := os.WriteFile(filepath.Join(r.mainRoot, "untracked.txt"), []byte("uncommitted\n"), 0o644); err != nil {
				t.Fatalf("write untracked.txt: %v", err)
			}
		}
		const task = "implement feature from brief"
		result := r.s.createDelegate(context.Background(), delegateArgs{
			Task:      task,
			Isolation: isolation,
		})
		if result.Err != nil {
			t.Fatalf("createDelegate(isolation=%q): %v", isolation, result.Err)
		}
		sub := r.s.getSub(result.ChildSessionID)
		if sub == nil {
			t.Fatal("missing child subagent")
		}
		<-sub.done
		sub.sess.mu.Lock()
		frozen := sub.sess.systemPromptFrozen
		cachedPrompt := sub.sess.cachedSystemPrompt
		var envTurns []string
		var userInput string
		for _, turn := range sub.sess.history {
			switch turn.Kind {
			case schema.TurnEnvironment:
				envTurns = append(envTurns, turn.Message.Text())
			case schema.TurnUserInput:
				userInput = turn.Message.Text()
			}
		}
		sub.sess.mu.Unlock()
		aggregate := delegateAggregateSnapshot(t, r.s.delegateController, result.DelegateID)
		if aggregate.Descriptor.Task != task {
			t.Fatalf("descriptor.Task = %q, want unchanged %q", aggregate.Descriptor.Task, task)
		}
		return result, envTurns, userInput, frozen, cachedPrompt, task
	}

	newPromptRepo := func(t *testing.T) *wtRepo {
		t.Helper()
		cfg := worktreeTestSessionConfig()
		cfg.testOnly.minimalWorktreeToolRegistry = false
		cfg.testOnly.minimalSystemPrompt = false
		return newWorktreeRepoWithConfig(t, cfg, withSteps(func(llm.Request) llm.Response { return agenttest.FinalResponse("done") }))
	}
	normalizePrompt := func(prompt string, res delegateResult) string {
		if res.Worktree != nil {
			prompt = strings.ReplaceAll(prompt, res.Worktree.Path, "<LANE>")
		}
		prompt = strings.ReplaceAll(prompt, res.ChildSessionID, "<CHILD>")
		return prompt
	}

	cleanRepo := newPromptRepo(t)
	cleanRes, cleanEnvTurns, cleanInput, cleanFrozen, cleanPrompt, task := spawnAndInspect(t, cleanRepo, false, "worktree")
	if len(cleanRes.Warnings) != 0 {
		t.Fatalf("clean parent worktree spawn emitted unexpected warnings: %v", cleanRes.Warnings)
	}
	if len(cleanEnvTurns) != 1 {
		t.Fatalf("clean parent worktree spawn environment turns = %d (%v), want only the initial envctx turn", len(cleanEnvTurns), cleanEnvTurns)
	}
	if cleanInput != task {
		t.Fatalf("clean parent child input = %q, want exact task %q", cleanInput, task)
	}
	if !cleanFrozen {
		t.Fatal("clean parent child systemPromptFrozen = false, want true")
	}
	wantNormalizedPrompt := normalizePrompt(cleanPrompt, cleanRes)

	t.Run("dirty parent worktree isolation", func(t *testing.T) {
		t.Parallel()
		r := newPromptRepo(t)
		dirtyRes, dirtyEnvTurns, dirtyInput, dirtyFrozen, dirtyPrompt, task := spawnAndInspect(t, r, true, "worktree")
		if len(dirtyRes.Warnings) != 1 {
			t.Fatalf("dirty parent worktree spawn warnings = %v, want 1 advisory warning", dirtyRes.Warnings)
		}
		if !strings.Contains(dirtyRes.Warnings[0], "2") {
			t.Fatalf("dirty parent warning = %q, want porcelain entry count 2", dirtyRes.Warnings[0])
		}
		if len(dirtyEnvTurns) != len(cleanEnvTurns)+1 {
			t.Fatalf("dirty parent child environment turns = %d (%v), want %d", len(dirtyEnvTurns), dirtyEnvTurns, len(cleanEnvTurns)+1)
		}
		addedEnv := dirtyEnvTurns[len(dirtyEnvTurns)-1]
		if !strings.HasPrefix(addedEnv, "<environment_context>") || !strings.HasSuffix(addedEnv, "</environment_context>") || !strings.Contains(addedEnv, "2") {
			t.Fatalf("dirty parent child environment turn = %q, want <environment_context> block with count 2", addedEnv)
		}
		if dirtyInput != task {
			t.Fatalf("dirty parent child input = %q, want untouched task %q", dirtyInput, task)
		}
		if !dirtyFrozen {
			t.Fatal("dirty parent child systemPromptFrozen = false, want true")
		}
		gotPrompt := strings.ReplaceAll(normalizePrompt(dirtyPrompt, dirtyRes), r.mainRoot, cleanRepo.mainRoot)
		if gotPrompt != wantNormalizedPrompt {
			t.Fatal("dirty parent mutated child cachedSystemPrompt; prompt caching invariant broken")
		}
	})

	t.Run("dirty parent non-worktree isolation unaffected", func(t *testing.T) {
		t.Parallel()
		r := newPromptRepo(t)
		sharedRes, sharedEnvTurns, sharedInput, sharedFrozen, _, task := spawnAndInspect(t, r, true, "")
		if len(sharedRes.Warnings) != 0 {
			t.Fatalf("non-worktree dirty parent spawn emitted unexpected warnings: %v", sharedRes.Warnings)
		}
		if len(sharedEnvTurns) != len(cleanEnvTurns) {
			t.Fatalf("non-worktree dirty parent environment turns = %d (%v), want %d", len(sharedEnvTurns), sharedEnvTurns, len(cleanEnvTurns))
		}
		if sharedInput != task {
			t.Fatalf("non-worktree dirty parent child input = %q, want exact task %q", sharedInput, task)
		}
		if !sharedFrozen {
			t.Fatal("non-worktree child systemPromptFrozen = false, want true")
		}
	})

	t.Run("dirty parent preserves slash command expansion", func(t *testing.T) {
		t.Parallel()
		pluginDir := makePluginDir(t, "probe-plugin")
		skillDir := filepath.Join(pluginDir, "skills", "probe")
		if err := os.MkdirAll(skillDir, 0o755); err != nil {
			t.Fatalf("mkdir skill dir: %v", err)
		}
		const skillBody = "SKILL_SENTINEL_BODY"
		if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: probe\ndescription: probe skill\n---\n"+skillBody+"\n"), 0o644); err != nil {
			t.Fatalf("write SKILL.md: %v", err)
		}
		cfg := worktreeTestSessionConfig()
		cfg.testOnly.minimalWorktreeToolRegistry = false
		cfg.PluginDirs = []string{pluginDir}
		var sawSkill, sawDirtyEnv bool
		r := newWorktreeRepoWithConfig(t, cfg, withSteps(func(req llm.Request) llm.Response {
			for _, m := range req.Messages {
				text := m.Text()
				if strings.Contains(text, skillBody) {
					sawSkill = true
				}
				if strings.HasPrefix(text, "<environment_context>") && strings.HasSuffix(text, "</environment_context>") && !strings.Contains(text, "cwd:") {
					sawDirtyEnv = true
				}
			}
			return agenttest.FinalResponse("done")
		}))
		if err := os.WriteFile(filepath.Join(r.mainRoot, "untracked.txt"), []byte("dirty\n"), 0o644); err != nil {
			t.Fatalf("write untracked.txt: %v", err)
		}
		res := r.s.createDelegate(context.Background(), delegateArgs{
			Task:      "/probe check",
			Isolation: "worktree",
		})
		if res.Err != nil {
			t.Fatalf("createDelegate: %v", res.Err)
		}
		if sub := r.s.getSub(res.ChildSessionID); sub != nil {
			<-sub.done
		}
		if !sawSkill {
			t.Fatal("child LLM request did not receive expanded slash-command skill body on dirty parent checkout")
		}
		if !sawDirtyEnv {
			t.Fatal("child LLM request did not receive <environment_context> dirty-parent notice")
		}
	})
}
