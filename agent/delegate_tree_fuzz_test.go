//go:build evenerfuzz

package agent

import (
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
)

func FuzzDelegateControllerTransitions(f *testing.F) {
	f.Add([]byte{0, 2, 3, 4, 5, 6, 2, 3, 4, 5})
	f.Add([]byte{0, 1, 0, 2, 3, 4, 5, 8, 9})
	f.Add([]byte{0, 2, 3, 4, 5, 7, 2, 5})
	f.Fuzz(func(t *testing.T, program []byte) {
		if len(program) > 64 {
			program = program[:64]
		}
		c, _ := newDelegateControllerTestHarness(t, 3, 2)
		seenGeneration := make(map[string]uint64)
		closed := make(map[string]bool)
		runtimes := make(map[string]*Session)

		for _, operation := range program {
			switch operation % 10 {
			case 0:
				_, _ = c.ReserveCreate(rootDelegateActor("root-session"), delegateControllerCreateDescriptor())
			case 1:
				if reservation := firstDelegateControllerReservation(c); reservation != nil {
					_ = c.AbortStart(reservation)
				}
			case 2:
				if reservation := firstDelegateControllerReservation(c); reservation != nil {
					_, _ = c.CommitStart(reservation)
				}
			case 3:
				if lease, ok := firstDelegateControllerBinding(c, false); ok {
					runtime := &Session{}
					if c.AttachRuntime(lease, runtime) == nil {
						runtimes[lease.delegateID] = runtime
					}
				}
			case 4:
				if lease, ok := firstDelegateControllerBinding(c, false); ok {
					_, _ = c.AdmitStartInput(lease, func() error { return nil })
				}
			case 5:
				if lease, ok := firstDelegateControllerBinding(c, true); ok {
					_, _ = c.FinishGeneration(lease, delegateFinish{outcome: delegatestore.OutcomeFailed, reason: "fuzz_finish"})
				}
			case 6:
				if id := firstDelegateControllerIdle(c, false); id != "" {
					_, _ = c.ReserveStart(rootDelegateActor("root-session"), id)
				}
			case 7:
				if id := firstDelegateControllerIdle(c, false); id != "" && runtimes[id] != nil {
					_, _ = c.ReserveAttention(runtimes[id], "attention-fuzz")
				}
			case 8:
				if id := firstDelegateControllerIdle(c, false); id != "" {
					c.mu.Lock()
					_, _ = c.appendLocked(delegatestore.Event{
						Kind:               delegatestore.EventDelegateResumabilityClosed,
						DelegateID:         id,
						ResumabilityClosed: &delegatestore.ResumabilityClosed{Reason: "fuzz_closed"},
					})
					c.mu.Unlock()
				}
			case 9:
				if id := firstDelegateControllerIdle(c, true); id != "" {
					if _, err := c.ReserveStart(rootDelegateActor("root-session"), id); err == nil {
						t.Fatalf("closed delegate %s reopened", id)
					}
				}
			}
			assertDelegateControllerFuzzInvariants(t, c, seenGeneration, closed)
		}
	})
}

func firstDelegateControllerReservation(c *delegateTreeController) *delegateStartReservation {
	c.mu.Lock()
	defer c.mu.Unlock()
	tokens := make([]uint64, 0, len(c.reservations))
	for token := range c.reservations {
		tokens = append(tokens, token)
	}
	sort.Slice(tokens, func(i, j int) bool { return tokens[i] < tokens[j] })
	if len(tokens) == 0 {
		return nil
	}
	return c.reservations[tokens[0]].receipt
}

func firstDelegateControllerBinding(c *delegateTreeController, requireReady bool) (delegateLease, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ids := delegateControllerSortedIDs(c.durable)
	for _, id := range ids {
		live := c.live[id]
		if live == nil || live.binding == nil || requireReady && !live.binding.Ready() {
			continue
		}
		return live.binding.Lease(), true
	}
	return delegateLease{}, false
}

func firstDelegateControllerIdle(c *delegateTreeController, closed bool) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, id := range delegateControllerSortedIDs(c.durable) {
		aggregate := c.durable[id]
		if closed && aggregate.Phase == delegatestore.PhaseClosed && !aggregate.Resumable {
			return id
		}
		if !closed && aggregate.Phase == delegatestore.PhaseIdle && aggregate.Resumable {
			return id
		}
	}
	return ""
}

func delegateControllerSortedIDs(state delegatestore.State) []string {
	ids := make([]string, 0, len(state))
	for id := range state {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func assertDelegateControllerFuzzInvariants(t *testing.T, c *delegateTreeController, seenGeneration map[string]uint64, closed map[string]bool) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()

	wantTurns, wantDrives := 0, 0
	for _, reservation := range c.reservations {
		if reservation.capacityKind == delegateDriveCapacity {
			wantDrives++
		} else {
			wantTurns++
		}
	}
	for id, aggregate := range c.durable {
		if aggregate.Generation < seenGeneration[id] {
			t.Fatalf("delegate %s generation regressed from %d to %d", id, seenGeneration[id], aggregate.Generation)
		}
		seenGeneration[id] = aggregate.Generation
		if closed[id] && aggregate.Resumable {
			t.Fatalf("delegate %s reopened resumability", id)
		}
		if !aggregate.Resumable {
			closed[id] = true
		}
		live := c.live[id]
		if live != nil && live.binding != nil {
			if !aggregate.CurrentRunOpen || live.binding.Lease().delegateID != id || live.binding.Lease().generation != aggregate.Generation {
				t.Fatalf("delegate %s binding %#v does not match durable aggregate %#v", id, live.binding, aggregate)
			}
			if aggregate.Trigger == delegatestore.TriggerAttention {
				wantDrives++
			} else {
				wantTurns++
			}
		}
		for _, delivery := range aggregate.PendingDeliveries {
			if err := pendingDeliveryIDShapeError(id, delivery); err != nil {
				t.Fatalf("delegate %s used non-deterministic durable correlation: %v", id, err)
			}
		}
	}
	if c.turnsInUse != wantTurns || c.drivesInUse != wantDrives {
		t.Fatalf("capacity = (%d,%d), reservations+bindings = (%d,%d)", c.turnsInUse, c.drivesInUse, wantTurns, wantDrives)
	}
	events, err := c.store.Load()
	if err != nil {
		t.Fatalf("Load persisted events: %v", err)
	}
	folded, err := delegatestore.Fold(events)
	if err != nil {
		t.Fatalf("Fold persisted events: %v", err)
	}
	if !reflect.DeepEqual(folded, c.durable) {
		t.Fatalf("persisted fold differs from c.durable:\n got %#v\nwant %#v", folded, c.durable)
	}
}

// pendingDeliveryIDShapeError reports a pending delivery whose id is not the
// deterministic one its packet kind names: <id>/delivery/<generation> for a
// generation's report, <id>/update/<journal seq> for an update.
func pendingDeliveryIDShapeError(delegateID string, delivery delegatestore.PendingDelivery) error {
	if delivery.Packet.Kind == delegatestore.PacketUpdate {
		seqText, found := strings.CutPrefix(delivery.DeliveryID, delegateID+"/update/")
		seq, err := strconv.ParseUint(seqText, 10, 64)
		if !found || err != nil || seq == 0 || delegatestore.UpdateDeliveryID(delegateID, seq) != delivery.DeliveryID {
			return fmt.Errorf("update delivery ID %q, want %s/update/<seq>", delivery.DeliveryID, delegateID)
		}
		return nil
	}
	if want := delegateDeliveryID(delegateID, delivery.Generation); delivery.DeliveryID != want {
		return fmt.Errorf("delivery ID %q, want %q", delivery.DeliveryID, want)
	}
	return nil
}

func FuzzDelegateRestartEquivalence(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3})
	f.Add([]byte{1, 0, 3, 2, 1})
	f.Fuzz(func(t *testing.T, program []byte) {
		if len(program) > 32 {
			program = program[:32]
		}
		uninterrupted, _ := newDelegateControllerTestHarness(t, 4, 2)
		restarting, path := newDelegateControllerTestHarness(t, 4, 2)
		seedRestartFuzzHistory(t, uninterrupted, program)
		seedRestartFuzzHistory(t, restarting, program)
		seedDelegateShellStoreAt(t, filepath.Join(jobsDir(uninterrupted.stateDir, "child-dlg_child"), "jobs.jsonl"))
		seedDelegateShellStoreAt(t, filepath.Join(jobsDir(restarting.stateDir, "child-dlg_child"), "jobs.jsonl"))

		// Process-local delivery claims and receipts do not survive a process
		// boundary. The uninterrupted comparison drops the same evidence while
		// the restarted controller proves it is absent after reopen.
		uninterrupted.mu.Lock()
		uninterrupted.deliveries = make(map[uint64]*delegateDeliveryAdmission)
		uninterrupted.deliveryClaims = make(map[string]*delegateDeliveryClaim)
		uninterrupted.evidenceVersion++
		uninterrupted.mu.Unlock()
		restarted := reopenDelegateController(t, restarting, path)

		reconcileRestartFuzzToQuiescence(t, uninterrupted)
		reconcileRestartFuzzToQuiescence(t, restarted)
		if !reflect.DeepEqual(uninterrupted.durable, restarted.durable) {
			t.Fatalf("restart state differs:\nuninterrupted=%#v\nrestarted=%#v", uninterrupted.durable, restarted.durable)
		}
		if len(restarted.live) != 0 {
			t.Fatalf("restart constructed runtime/provider state: %#v", restarted.live)
		}
		for name, controller := range map[string]*delegateTreeController{"uninterrupted": uninterrupted, "restarted": restarted} {
			rawShell, err := delegatetree.CollectShellRuntimeLossEvidence(filepath.Join(jobsDir(controller.stateDir, "child-dlg_child"), "jobs.jsonl"))
			shell := shellRuntimeLossEvidence{runningJobIDs: rawShell.RunningJobIDs, pendingNotification: fromCoreShellIDs(rawShell.PendingNotification), terminalWatchJobIDs: rawShell.TerminalWatchJobIDs, unnotifiedTerminal: fromCoreShellIDs(rawShell.UnnotifiedTerminal)}
			if err != nil {
				t.Fatalf("%s collect repaired shell: %v", name, err)
			}
			if len(shell.runningJobIDs) != 0 || len(shell.pendingNotification) != 0 {
				t.Fatalf("%s shell evidence survived quiescence: %#v", name, shell)
			}
		}
		completedMembers := completedDelegateStopMembers(t, restarted)
		for senderID, aggregate := range restarted.durable {
			for _, delivery := range aggregate.PendingDeliveries {
				if _, covered := completedMembers[delivery.OwnerDelegateID]; covered {
					t.Fatalf("covered-owner delivery survived completion: sender=%s owner=%s", senderID, delivery.OwnerDelegateID)
				}
			}
		}
	})
}

func reconcileRestartFuzzToQuiescence(t *testing.T, c *delegateTreeController) {
	t.Helper()
	for cycle := 0; cycle < 32; cycle++ {
		evidence, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
		if err != nil {
			t.Fatalf("cycle %d collect evidence: %v", cycle, err)
		}
		plans, err := c.Reconcile(evidence)
		if err != nil {
			t.Fatalf("cycle %d Reconcile: %v", cycle, err)
		}
		for _, plan := range plans.shellRepairs {
			if err := executeDelegateShellRepair(plan, c.now()); err != nil {
				t.Fatalf("cycle %d shell repair: %v", cycle, err)
			}
		}
		for _, plan := range plans.attention {
			if err := c.executeDelegateAttentionCleanup(plan); err != nil {
				t.Fatalf("cycle %d attention cleanup: %v", cycle, err)
			}
		}
		if c.stop == nil && len(plans.shellRepairs) == 0 && len(plans.attention) == 0 {
			return
		}
	}
	t.Fatal("reconciliation did not reach quiescence in 32 monotonic cycles")
}

func completedDelegateStopMembers(t *testing.T, c *delegateTreeController) map[string]struct{} {
	t.Helper()
	events, err := c.store.Load()
	if err != nil {
		t.Fatalf("Load completed stop events: %v", err)
	}
	targetID := ""
	for _, event := range events {
		if event.Kind == delegatestore.EventDelegateSubtreeStopCompleted && event.SubtreeStopCompleted != nil {
			targetID = event.DelegateID
		}
	}
	if targetID == "" {
		t.Fatal("restart fuzz did not complete its durable stop")
	}
	members := map[string]struct{}{targetID: {}}
	for changed := true; changed; {
		changed = false
		for id, aggregate := range c.durable {
			if aggregate == nil {
				continue
			}
			if _, included := members[id]; included {
				continue
			}
			if _, parentIncluded := members[aggregate.Descriptor.ParentDelegateID]; parentIncluded {
				members[id] = struct{}{}
				changed = true
			}
		}
	}
	return members
}

func seedRestartFuzzHistory(t *testing.T, c *delegateTreeController, program []byte) {
	t.Helper()
	seedDelegateControllerIdle(t, c, "dlg_parent", "")
	seedDelegateControllerIdle(t, c, "dlg_child", "dlg_parent")
	for step, operation := range program {
		switch operation % 4 {
		case 0:
			aggregate := c.durable["dlg_child"]
			if aggregate.Phase == delegatestore.PhaseIdle && aggregate.PendingStopSeq == 0 {
				seedDelegateControllerDelivery(t, c, "dlg_child")
			}
		case 1:
			aggregate := c.durable["dlg_parent"]
			if aggregate.Phase != delegatestore.PhaseIdle || aggregate.PendingStopSeq != 0 {
				continue
			}
			c.mu.Lock()
			_, err := c.appendLocked(delegateControllerRunStartedEvent("dlg_parent", aggregate.Generation+1, delegatestore.TriggerOwnerInput, c.now()))
			c.mu.Unlock()
			if err != nil {
				t.Fatalf("step %d seed running parent: %v", step, err)
			}
		case 2:
			aggregate := c.durable["dlg_child"]
			if aggregate.Phase != delegatestore.PhaseIdle || aggregate.PendingStopSeq != 0 {
				continue
			}
			lease := delegateLease{delegateID: "dlg_child", generation: aggregate.Generation + 1}
			packet := delegateControllerReportedPacket("prepared")
			c.mu.Lock()
			_, err := c.appendLocked(
				delegateControllerRunStartedEvent(lease.delegateID, lease.generation, delegatestore.TriggerOwnerInput, c.now()),
				delegatestore.Event{Kind: delegatestore.EventDelegateTerminalPrepared, DelegateID: lease.delegateID, TerminalPrepared: &delegatestore.TerminalPrepared{Generation: lease.generation, Packet: packet}},
			)
			c.mu.Unlock()
			if err != nil {
				t.Fatalf("step %d seed prepared child: %v", step, err)
			}
		case 3:
			if c.stop == nil {
				_, _, _, _ = c.StopSubtree(rootDelegateActor("root-session"), "dlg_parent")
			}
		}
	}
	if c.stop == nil {
		if _, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_parent"); err != nil {
			t.Fatalf("final StopSubtree: %v", err)
		}
	}
	events, err := c.store.Load()
	if err != nil {
		t.Fatalf("Load seeded history: %v", err)
	}
	_, c.reconcileOrder = delegatestore.RecoverRuns(events, c.durable, leaseForRun)
}
