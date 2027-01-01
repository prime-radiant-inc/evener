package admission

import (
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// TestSessionIsQuiesced covers isQuiesced.
func TestSessionIsQuiesced(t *testing.T) {
	t.Parallel()
	// Not running and no claimed turn -> quiesced.
	if !isQuiesced(false, "") {
		t.Fatal("not running with no turn should be quiesced")
	}
	// Running -> not quiesced.
	if isQuiesced(true, "") {
		t.Fatal("running should not be quiesced")
	}
	// Not running but has claimed turn -> not quiesced.
	if isQuiesced(false, "turn_1") {
		t.Fatal("has claimed turn should not be quiesced")
	}
	// Running with claimed turn -> not quiesced.
	if isQuiesced(true, "turn_1") {
		t.Fatal("running with turn should not be quiesced")
	}
	// Whitespace-only turn ID counts as empty.
	if !isQuiesced(false, "  ") {
		t.Fatal("whitespace-only turn ID should count as quiesced")
	}
}

// TestReconcileClientSteeringTable walks every rule of ReconcileSteering
// (see its doc comment) on a snapshot built for the row, and checks the one
// action the rule promises.
func TestReconcileClientSteeringTable(t *testing.T) {
	t.Parallel()
	const id, turn = "cm-steer", "turn_m7"
	build := func(pending, held bool) mutationstore.Snapshot {
		s := mutationstore.NewEmptySnapshot("s1")
		s.SteeringOrder = []string{id}
		s.SteeringHeld = held
		if pending {
			s.PendingExecutions[id] = appwire.PendingMutation{
				ClientMutationID: id,
				Method:           mutationstore.MethodSteer,
				TurnID:           turn,
				ExecutionState:   "accepted",
				ProjectionState:  appwire.MutationProjectionPending,
			}
			s.Journal[id] = mutationstore.Record{ClientMutationID: id, Method: mutationstore.MethodSteer, StableTurnID: turn, OperationState: mutationstore.OperationApplied, ExecutionState: "accepted"}
		}
		return s
	}
	recorded := func(string) string { return "incorporated" }
	recordedFailed := func(string) string { return "failed" }
	unrecorded := func(string) string { return "" }
	cases := []struct {
		row      string
		pending  bool
		held     bool
		recorded func(string) string
		stopping bool
		// wantPending is whether the steer is still a pending execution after;
		// wantInOrder whether the order still names it; wantHeld the hold.
		wantPending bool
		wantInOrder bool
		wantHeld    bool
	}{
		{"0 accepted, recorded: finalized (the append landed, the mark did not)", true, false, recorded, false, false, false, false},
		{"0 accepted, recorded as a selection failure: retired as failed", true, false, recordedFailed, false, false, false, false},
		{"0 accepted, recorded, Stop: finalized, not parked", true, false, recorded, true, false, false, false},
		{"0 accepted, recorded, held, last steer: finalized and the hold released (H)", true, true, recorded, true, false, false, false},
		{"1 absent: stale order entry dropped", false, false, unrecorded, false, false, false, false},
		{"1 absent, held: dropped and the hold naming nothing released (H)", false, true, unrecorded, false, false, false, false},
		{"1 absent, Stop: dropped, nothing to park", false, false, unrecorded, true, false, false, false},
		{"2 accepted, Stop: parked", true, false, unrecorded, true, true, true, true},
		{"2 accepted, held, Stop: left parked", true, true, unrecorded, true, true, true, true},
		{"accepted, restore: left runnable, no arm", true, false, unrecorded, false, true, true, false},
		{"accepted, held, restore: left parked (release only, never arm)", true, true, unrecorded, false, true, true, true},
	}
	for _, tc := range cases {
		t.Run(tc.row, func(t *testing.T) {
			snapshot := build(tc.pending, tc.held)
			ReconcileSteering(&snapshot, tc.recorded, tc.stopping)
			inOrder := false
			for _, o := range snapshot.SteeringOrder {
				inOrder = inOrder || o == id
			}
			_, pending := snapshot.PendingExecutions[id]
			if inOrder != tc.wantInOrder || pending != tc.wantPending || snapshot.SteeringHeld != tc.wantHeld {
				t.Fatalf("inOrder=%v pending=%v held=%v, want inOrder=%v pending=%v held=%v",
					inOrder, pending, snapshot.SteeringHeld, tc.wantInOrder, tc.wantPending, tc.wantHeld)
			}
			if tc.pending && !tc.wantPending {
				if snapshot.Journal[id].ExecutionState != tc.recorded(id) || snapshot.Journal[id].OperationState != mutationstore.OperationTerminal {
					t.Fatalf("retired steer's journal = %q/%q, want terminal/%s", snapshot.Journal[id].OperationState, snapshot.Journal[id].ExecutionState, tc.recorded(id))
				}
			}
		})
	}
}

func TestReconcileRecoveredSteering(t *testing.T) {
	t.Parallel()
	snapshot := mutationstore.NewEmptySnapshot("s1")
	snapshot.SteeringHeld = true
	snapshot.SteeringOrder = []string{"steer-incorporated", "steer-failed", "steer-remnant", "steer-waiting"}
	for _, item := range []struct{ id, turn string }{
		{"steer-incorporated", "turn_incorporated"},
		{"steer-failed", "turn_failed"},
		{"steer-waiting", "turn_waiting"},
	} {
		snapshot.PendingExecutions[item.id] = appwire.PendingMutation{
			ClientMutationID: item.id,
			Method:           mutationstore.MethodSteer,
			TurnID:           item.turn,
			ExecutionState:   "accepted",
			ProjectionState:  appwire.MutationProjectionPending,
		}
		snapshot.Journal[item.id] = mutationstore.Record{
			ClientMutationID: item.id,
			Method:           mutationstore.MethodSteer,
			StableTurnID:     item.turn,
			OperationState:   mutationstore.OperationApplied,
			ExecutionState:   "accepted",
			ProjectionState:  appwire.MutationProjectionPending,
			Payload:          []byte(`{}`),
		}
	}
	snapshot.DaemonSteering = []mutationstore.DaemonSteering{
		{ID: "daemon-recorded", TurnID: "turn_daemon_recorded", Text: "recorded"},
		{ID: "daemon-waiting", TurnID: "turn_daemon_waiting", Text: "waiting"},
	}

	recorded := map[string]string{
		"steer-incorporated": "incorporated",
		"steer-failed":       "failed",
		"daemon-recorded":    "incorporated",
	}
	ReconcileRecoveredSteering(&snapshot, func(id string) string { return recorded[id] })

	if !snapshot.SteeringHeld {
		t.Fatal("recovered steering reconciliation changed the hold")
	}
	if !slices.Equal(snapshot.SteeringOrder, []string{"steer-waiting"}) {
		t.Fatalf("steering order = %v, want only the waiting steer", snapshot.SteeringOrder)
	}
	if _, ok := snapshot.PendingExecutions["steer-waiting"]; !ok || len(snapshot.PendingExecutions) != 1 {
		t.Fatalf("pending executions = %+v, want only the waiting steer", snapshot.PendingExecutions)
	}
	for id, state := range map[string]string{"steer-incorporated": "incorporated", "steer-failed": "failed"} {
		record := snapshot.Journal[id]
		if record.OperationState != mutationstore.OperationTerminal || record.ExecutionState != state ||
			record.ProjectionState != appwire.MutationProjectionReflected || record.Payload != nil {
			t.Fatalf("record %s = %+v, want terminal/%s reflected without payload", id, record, state)
		}
	}
	if record := snapshot.Journal["steer-waiting"]; record.ExecutionState != "accepted" || record.Payload == nil {
		t.Fatalf("waiting steer record = %+v, want untouched", record)
	}
	if !slices.Equal(snapshot.DaemonSteering, []mutationstore.DaemonSteering{
		{ID: "daemon-waiting", TurnID: "turn_daemon_waiting", Text: "waiting"},
	}) {
		t.Fatalf("daemon steering = %+v, want only the unrecorded entry", snapshot.DaemonSteering)
	}
}

func TestRemoveClientMutationSteeringOrder(t *testing.T) {
	t.Parallel()
	t.Run("found and removed", func(t *testing.T) {
		snap := &mutationstore.Snapshot{
			SteeringOrder: []string{"cm_1", "cm_2", "cm_3"},
		}
		RemoveSteeringOrder(snap, "cm_2")
		if len(snap.SteeringOrder) != 2 {
			t.Fatalf("expected 2 remaining, got %d", len(snap.SteeringOrder))
		}
		if snap.SteeringOrder[0] != "cm_1" || snap.SteeringOrder[1] != "cm_3" {
			t.Fatalf("steeringOrder = %v", snap.SteeringOrder)
		}
	})
	t.Run("not found", func(t *testing.T) {
		snap := &mutationstore.Snapshot{
			SteeringOrder: []string{"cm_1", "cm_2"},
		}
		RemoveSteeringOrder(snap, "cm_999")
		if len(snap.SteeringOrder) != 2 {
			t.Fatalf("expected 2 remaining (nothing removed)")
		}
	})
	t.Run("empty order", func(t *testing.T) {
		snap := &mutationstore.Snapshot{}
		RemoveSteeringOrder(snap, "cm_1")
		if len(snap.SteeringOrder) != 0 {
			t.Fatalf("expected 0 remaining")
		}
	})
	t.Run("first element", func(t *testing.T) {
		snap := &mutationstore.Snapshot{
			SteeringOrder: []string{"cm_1", "cm_2"},
		}
		RemoveSteeringOrder(snap, "cm_1")
		if len(snap.SteeringOrder) != 1 || snap.SteeringOrder[0] != "cm_2" {
			t.Fatalf("steeringOrder = %v", snap.SteeringOrder)
		}
	})
	t.Run("last element", func(t *testing.T) {
		snap := &mutationstore.Snapshot{
			SteeringOrder: []string{"cm_1", "cm_2"},
		}
		RemoveSteeringOrder(snap, "cm_2")
		if len(snap.SteeringOrder) != 1 || snap.SteeringOrder[0] != "cm_1" {
			t.Fatalf("steeringOrder = %v", snap.SteeringOrder)
		}
	})
}

func TestReturnClaimedQueuedMutation(t *testing.T) {
	t.Parallel()
	t.Run("valid return", func(t *testing.T) {
		snap := &mutationstore.Snapshot{
			InputQueue: []mutationstore.QueueEntry{
				{ID: "q_other", ClientMutationID: "cm_other"},
			},
			AcceptedTurns:      5,
			BudgetReservations: map[string]mutationstore.BudgetReservation{},
			PendingExecutions: map[string]appwire.PendingMutation{
				"cm_1": {
					QueueEntryIDs: []string{"q_1"},
					TurnID:        "turn_1",
					Input:         []appwire.InputItem{{Type: "text", Text: "msg"}},
					Method:        mutationstore.MethodQueue,
				},
			},
			ActiveTurnID: "turn_1",
		}
		record := &mutationstore.Record{Method: mutationstore.MethodQueue}
		err := ReturnClaimedQueued(snap, "cm_1", snap.PendingExecutions["cm_1"], record)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		// Entry should be prepended to queue
		if len(snap.InputQueue) != 2 {
			t.Fatalf("expected 2 queue entries, got %d", len(snap.InputQueue))
		}
		if snap.InputQueue[0].ID != "q_1" {
			t.Fatalf("first entry should be q_1, got %q", snap.InputQueue[0].ID)
		}
		// AcceptedTurns should be decremented
		if snap.AcceptedTurns != 4 {
			t.Fatalf("AcceptedTurns = %d, want 4", snap.AcceptedTurns)
		}
		// Budget reservation should be set
		if _, ok := snap.BudgetReservations["cm_1"]; !ok {
			t.Fatalf("expected budget reservation for cm_1")
		}
		// PendingExecutions should be deleted
		if _, ok := snap.PendingExecutions["cm_1"]; ok {
			t.Fatalf("expected cm_1 to be deleted from PendingExecutions")
		}
		// ActiveTurnID should be cleared
		if snap.ActiveTurnID != "" {
			t.Fatalf("expected ActiveTurnID to be cleared")
		}
		// Record projection state should be set
		if record.ProjectionState != appwire.MutationProjectionPending {
			t.Fatalf("projectionState = %v", record.ProjectionState)
		}
	})
	t.Run("wrong number of queue entry IDs", func(t *testing.T) {
		snap := &mutationstore.Snapshot{
			PendingExecutions: map[string]appwire.PendingMutation{
				"cm_1": {
					QueueEntryIDs: []string{"q_1", "q_2"}, // 2 IDs, should be 1
				},
			},
		}
		record := &mutationstore.Record{}
		err := ReturnClaimedQueued(snap, "cm_1", snap.PendingExecutions["cm_1"], record)
		if err == nil {
			t.Fatalf("expected error")
		}
		if !strings.Contains(err.Error(), "has 2 queue entry IDs") {
			t.Fatalf("expected error about 2 queue entry IDs, got %v", err)
		}
	})
	t.Run("returned entry keeps the manager author", func(t *testing.T) {
		snap := &mutationstore.Snapshot{
			BudgetReservations: map[string]mutationstore.BudgetReservation{},
			PendingExecutions: map[string]appwire.PendingMutation{
				"cm_1": {
					QueueEntryIDs: []string{"q_1"},
					TurnID:        "turn_1",
					Input:         []appwire.InputItem{{Type: "text", Text: "steer"}},
					Method:        mutationstore.MethodQueue,
				},
			},
		}
		manager := schema.SessionActor{Kind: "manager", ManagerRef: "local:manager"}
		record := &mutationstore.Record{Method: mutationstore.MethodQueue, Actor: manager}
		if err := ReturnClaimedQueued(snap, "cm_1", snap.PendingExecutions["cm_1"], record); err != nil {
			t.Fatal(err)
		}
		if len(snap.InputQueue) != 1 {
			t.Fatalf("expected 1 queue entry, got %d", len(snap.InputQueue))
		}
		if got := snap.InputQueue[0].Actor; got != manager {
			t.Fatalf("requeued entry actor = %#v, want the manager author %#v", got, manager)
		}
	})
	t.Run("zero accepted turns stays zero", func(t *testing.T) {
		snap := &mutationstore.Snapshot{
			AcceptedTurns:      0,
			BudgetReservations: map[string]mutationstore.BudgetReservation{},
			PendingExecutions: map[string]appwire.PendingMutation{
				"cm_1": {
					QueueEntryIDs: []string{"q_1"},
					Input:         []appwire.InputItem{{Type: "text", Text: "msg"}},
					Method:        mutationstore.MethodQueue,
				},
			},
		}
		record := &mutationstore.Record{Method: mutationstore.MethodQueue}
		err := ReturnClaimedQueued(snap, "cm_1", snap.PendingExecutions["cm_1"], record)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if snap.AcceptedTurns != 0 {
			t.Fatalf("expected 0 accepted turns, got %d", snap.AcceptedTurns)
		}
	})
}

// TestReserveStopFencesTheTargetTheSampleNames covers ReserveStop's target
// rule: the durable slot names the cancelled turn, except beside an
// accepted-but-unrun start, where the sampled execution is named instead and
// an accepted bystander is never retired.
func TestReserveStopFencesTheTargetTheSampleNames(t *testing.T) {
	t.Parallel()
	const stopID = "stop-1"
	build := func(active string, pendings map[string]appwire.PendingMutation) *mutationstore.Snapshot {
		s := mutationstore.NewEmptySnapshot("s1")
		s.ActiveTurnID = active
		s.PendingExecutions = pendings
		for id, pending := range pendings {
			s.Journal[id] = mutationstore.Record{ClientMutationID: id, Method: pending.Method, StableTurnID: pending.TurnID}
		}
		return &s
	}
	start := func(state string) map[string]appwire.PendingMutation {
		return map[string]appwire.PendingMutation{"start-1": {ClientMutationID: "start-1", Method: mutationstore.MethodStart, TurnID: "turn_m1", ExecutionState: state}}
	}
	cases := []struct {
		row    string
		active string
		// The pending executions beside the active slot.
		pendings     map[string]appwire.PendingMutation
		sample       StopSample
		fencePending bool
		// wantFenced is the turn the fence names; "" with wantAccepted means
		// the Stop was refused and the snapshot is otherwise untouched.
		wantFenced   string
		wantAccepted bool
	}{
		{row: "claimed turn owning the slot: fenced", active: "turn_m1", pendings: start("claimed"), sample: StopSample{Running: true, Processing: true, ExecutionRunning: true, ExecutionTurnID: "turn_m1"}, wantFenced: "turn_m1", wantAccepted: true},
		{row: "accepted bystander beside a processing continuation: nothing fenced", active: "turn_m1", pendings: start("accepted"), sample: StopSample{Running: true, Processing: true}, wantFenced: "", wantAccepted: true},
		{row: "accepted bystander beside a running execution: the execution is fenced", active: "turn_m1", pendings: start("accepted"), sample: StopSample{Running: true, Processing: true, ExecutionRunning: true, ExecutionTurnID: "turn_x"}, wantFenced: "turn_x", wantAccepted: true},
		{row: "quiesced: refused", active: "", pendings: nil, sample: StopSample{}, wantAccepted: false},
		{row: "a pending fence: refused", active: "turn_m1", pendings: start("claimed"), sample: StopSample{Running: true, Processing: true, ExecutionRunning: true, ExecutionTurnID: "turn_m1"}, fencePending: true, wantAccepted: false},
	}
	for _, tc := range cases {
		t.Run(tc.row, func(t *testing.T) {
			snapshot := build(tc.active, tc.pendings)
			if tc.fencePending {
				snapshot.InterruptFence = &mutationstore.InterruptFence{ClientMutationID: "stop-0", ExpectedTurnID: "turn_m0"}
			}
			record := &mutationstore.Record{ClientMutationID: stopID, Method: mutationstore.MethodInterrupt, OperationState: mutationstore.OperationInFlight}
			ReserveStop(snapshot, record, tc.sample)
			if accepted := record.OperationState != mutationstore.OperationRejected; accepted != tc.wantAccepted {
				t.Fatalf("record state %q, want accepted=%v", record.OperationState, tc.wantAccepted)
			}
			if !tc.wantAccepted {
				if snapshot.QueueHeld || snapshot.SteeringHeld {
					t.Fatalf("a refused Stop parked input: queueHeld=%v steeringHeld=%v", snapshot.QueueHeld, snapshot.SteeringHeld)
				}
				if tc.fencePending && (snapshot.InterruptFence == nil || snapshot.InterruptFence.ClientMutationID != "stop-0") {
					t.Fatalf("fence=%+v, want the pending Stop's fence untouched", snapshot.InterruptFence)
				}
				return
			}
			if snapshot.InterruptFence == nil || snapshot.InterruptFence.ClientMutationID != stopID || snapshot.InterruptFence.ExpectedTurnID != tc.wantFenced || record.StableTurnID != tc.wantFenced {
				t.Fatalf("fence=%+v record turn=%q, want fenced %q", snapshot.InterruptFence, record.StableTurnID, tc.wantFenced)
			}
			if !snapshot.QueueHeld {
				t.Fatal("an accepted Stop left the queue runnable")
			}
		})
	}
}

// TestReserveStopHoldsOnlySteeringThatIsPending covers the Stop's steering
// hold: daemon steering and accepted steers are parked, and an empty rail
// arms no hold that would swallow the user's next steer.
func TestReserveStopHoldsOnlySteeringThatIsPending(t *testing.T) {
	t.Parallel()
	steers := func(state string) map[string]appwire.PendingMutation {
		return map[string]appwire.PendingMutation{"steer-1": {ClientMutationID: "steer-1", Method: mutationstore.MethodSteer, TurnID: "turn_m2", ExecutionState: state}}
	}
	daemon := []mutationstore.DaemonSteering{{ID: "nudge-1", TurnID: "turn_m3", Text: "nudge"}}
	cases := []struct {
		row      string
		pendings map[string]appwire.PendingMutation
		daemon   []mutationstore.DaemonSteering
		wantHeld bool
	}{
		{row: "nothing pending: no hold", wantHeld: false},
		{row: "accepted steer: held", pendings: steers("accepted"), wantHeld: true},
		{row: "incorporated steer: no hold", pendings: steers("incorporated"), wantHeld: false},
		{row: "daemon steering: held", daemon: daemon, wantHeld: true},
	}
	for _, tc := range cases {
		t.Run(tc.row, func(t *testing.T) {
			snapshot := mutationstore.NewEmptySnapshot("s1")
			snapshot.DaemonSteering = tc.daemon
			snapshot.PendingExecutions = tc.pendings
			for id := range tc.pendings {
				snapshot.SteeringOrder = append(snapshot.SteeringOrder, id)
			}
			record := &mutationstore.Record{ClientMutationID: "stop-1", Method: mutationstore.MethodInterrupt}
			ReserveStop(&snapshot, record, StopSample{Running: true, Processing: true})
			if snapshot.SteeringHeld != tc.wantHeld {
				t.Fatalf("SteeringHeld=%v, want %v", snapshot.SteeringHeld, tc.wantHeld)
			}
		})
	}
}

// TestFinalizeInterruptReturnsOnlyAnUnrecordedClaim covers FinalizeInterrupt's
// settlement of the fenced turn: an unrecorded claimed queue entry goes back to
// the head of the queue with its author, files and reservation, and a recorded
// one -- like every other pending naming the turn -- is retired as interrupted.
func TestFinalizeInterruptReturnsOnlyAnUnrecordedClaim(t *testing.T) {
	t.Parallel()
	const claimID, turnID = "queue-1", "turn_m5"
	files := []schema.AttachedFile{{Name: "notes.txt", Path: "/scratch/notes.txt"}}
	build := func() *mutationstore.Snapshot {
		s := mutationstore.NewEmptySnapshot("s1")
		s.ActiveTurnID = turnID
		s.InterruptFence = &mutationstore.InterruptFence{ClientMutationID: "stop-1", ExpectedTurnID: turnID}
		s.Journal["stop-1"] = mutationstore.Record{ClientMutationID: "stop-1", Method: mutationstore.MethodInterrupt, StableTurnID: turnID, ExecutionState: "interruptRequested"}
		actor := schema.SessionActor{Kind: "manager", ManagerRef: "local:manager"}
		s.Journal[claimID] = mutationstore.Record{ClientMutationID: claimID, Method: mutationstore.MethodQueue, Actor: actor, StableTurnID: turnID, ExecutionState: "claimed", Files: files}
		s.PendingExecutions[claimID] = appwire.PendingMutation{ClientMutationID: claimID, Method: mutationstore.MethodQueue, TurnID: turnID, ExecutionState: "claimed", QueueEntryIDs: []string{"q_1"}, Input: []appwire.InputItem{{Type: "text", Text: "msg"}}}
		return &s
	}
	t.Run("unrecorded: returned to the queue", func(t *testing.T) {
		snapshot := build()
		returned, err := FinalizeInterrupt(snapshot, "s1", func(string) string { return "" }, nil)
		if err != nil || !returned {
			t.Fatalf("returned=%v err=%v, want a returned claim", returned, err)
		}
		entry := snapshot.InputQueue[0]
		if len(snapshot.InputQueue) != 1 || entry.ID != "q_1" || entry.ClientMutationID != claimID || entry.Actor.Kind != "manager" || !slices.Equal(entry.Files, files) || len(entry.Input) != 1 {
			t.Fatalf("returned entry = %+v, want q_1 with its author, files and input", entry)
		}
		if snapshot.Journal[claimID].ExecutionState != "accepted" || snapshot.Journal[claimID].ProjectionState != appwire.MutationProjectionPending {
			t.Fatalf("returned record = %+v, want accepted and pending", snapshot.Journal[claimID])
		}
		if snapshot.BudgetReservations[claimID].Slots != 1 {
			t.Fatalf("reservations = %+v, want the claim's turn back", snapshot.BudgetReservations)
		}
		if snapshot.QueueRevision != 1 {
			t.Fatalf("QueueRevision=%d, want 1", snapshot.QueueRevision)
		}
		if snapshot.InterruptFence != nil || snapshot.ActiveTurnID != "" {
			t.Fatalf("fence=%+v active=%q, want both cleared", snapshot.InterruptFence, snapshot.ActiveTurnID)
		}
	})
	t.Run("recorded: retired interrupted, nothing returned", func(t *testing.T) {
		snapshot := build()
		returned, err := FinalizeInterrupt(snapshot, "s1", func(string) string { return "" }, map[string]bool{claimID: true})
		if err != nil || returned {
			t.Fatalf("returned=%v err=%v, want nothing returned", returned, err)
		}
		if _, pending := snapshot.PendingExecutions[claimID]; pending || len(snapshot.InputQueue) != 0 {
			t.Fatalf("a recorded claim went back: pending=%v queue=%d", pending, len(snapshot.InputQueue))
		}
		record := snapshot.Journal[claimID]
		if record.OperationState != mutationstore.OperationTerminal || record.ExecutionState != "interrupted" || record.ProjectionState != appwire.MutationProjectionReflected || record.Payload != nil {
			t.Fatalf("retired record = %+v, want terminal interrupted reflected with no payload", record)
		}
		if snapshot.InterruptFence != nil || snapshot.ActiveTurnID != "" {
			t.Fatalf("fence=%+v active=%q, want both cleared", snapshot.InterruptFence, snapshot.ActiveTurnID)
		}
		stop := snapshot.Journal["stop-1"]
		if stop.OperationState != mutationstore.OperationTerminal || stop.ExecutionState != "interrupted" || stop.Payload != nil || len(stop.Result) == 0 {
			t.Fatalf("Stop record = %+v, want a terminal interrupted record carrying its result", stop)
		}
	})
	t.Run("no fence: nothing to settle", func(t *testing.T) {
		snapshot := build()
		snapshot.InterruptFence = nil
		returned, err := FinalizeInterrupt(snapshot, "s1", func(string) string { return "" }, nil)
		if err != nil || returned || snapshot.ActiveTurnID != turnID {
			t.Fatalf("returned=%v err=%v active=%q, want an untouched snapshot", returned, err, snapshot.ActiveTurnID)
		}
	})
}

// TestFinalizeInterruptParksWithAStopAndRestoreDoesNotArm covers the
// steering settlement a Stop and a restore share: the Stop parks the steers
// the transcript does not hold and releases a hold naming nothing, and the
// restore retires what the transcript holds without arming a hold.
func TestFinalizeInterruptParksWithAStopAndRestoreDoesNotArm(t *testing.T) {
	t.Parallel()
	unrecorded := func(string) string { return "" }
	t.Run("Stop: unrecorded steer parked, recorded steer retired", func(t *testing.T) {
		snapshot := mutationstore.NewEmptySnapshot("s1")
		snapshot.InterruptFence = &mutationstore.InterruptFence{ClientMutationID: "stop-1"}
		snapshot.Journal["stop-1"] = mutationstore.Record{ClientMutationID: "stop-1", Method: mutationstore.MethodInterrupt}
		for _, id := range []string{"steer-unrecorded", "steer-recorded"} {
			snapshot.SteeringOrder = append(snapshot.SteeringOrder, id)
			snapshot.PendingExecutions[id] = appwire.PendingMutation{ClientMutationID: id, Method: mutationstore.MethodSteer, TurnID: "turn_" + id, ExecutionState: "accepted"}
			snapshot.Journal[id] = mutationstore.Record{ClientMutationID: id, Method: mutationstore.MethodSteer, StableTurnID: "turn_" + id}
		}
		if _, err := FinalizeInterrupt(&snapshot, "s1", func(id string) string {
			if id == "steer-recorded" {
				return "incorporated"
			}
			return ""
		}, nil); err != nil {
			t.Fatal(err)
		}
		if !snapshot.SteeringHeld {
			t.Fatal("the Stop left the unrecorded steer runnable")
		}
		if _, pending := snapshot.PendingExecutions["steer-recorded"]; pending || snapshot.Journal["steer-recorded"].ExecutionState != "incorporated" {
			t.Fatalf("recorded steer pending=%v record=%+v, want retired", pending, snapshot.Journal["steer-recorded"])
		}
		if _, pending := snapshot.PendingExecutions["steer-unrecorded"]; !pending || !slices.Contains(snapshot.SteeringOrder, "steer-unrecorded") {
			t.Fatal("the unrecorded steer did not wait in place, accepted")
		}
	})
	t.Run("restore: a hold naming nothing is released", func(t *testing.T) {
		snapshot := mutationstore.NewEmptySnapshot("s1")
		snapshot.SteeringHeld = true
		snapshot.SteeringOrder = []string{"gone"}
		ReconcileSteering(&snapshot, unrecorded, false)
		if snapshot.SteeringHeld || len(snapshot.SteeringOrder) != 0 {
			t.Fatalf("held=%v order=%v, want the hold released and the remnant dropped", snapshot.SteeringHeld, snapshot.SteeringOrder)
		}
	})
}

// A queue claim is durable. Falling through to autonomous work or idle would
// strand the claimed input, even if it only carries selections or steering.
func TestSelectDrainNextAction(t *testing.T) {
	t.Parallel()
	text := Input[string]{Text: "reply"}
	carrier := Input[string]{SteeringCarrier: true}
	image := Input[string]{Images: []string{"image"}}
	skill := Input[string]{SkillNames: []string{"review"}}
	command := Input[string]{CommandNames: []string{"status"}}
	cases := []struct {
		name string
		in   DrainInputs
		want DrainAction
		skip bool
	}{
		{"text entry while awaiting runs", DrainInputs{Awaiting: true, Queued: text.Runnable()}, RunQueued, true},
		{"carrier while awaiting runs", DrainInputs{Awaiting: true, Queued: carrier.Runnable()}, RunQueued, true},
		{"nothing queued while awaiting goes idle", DrainInputs{Awaiting: true}, GoIdle, true},
		{"notification does not run while awaiting", DrainInputs{Awaiting: true, NotificationsPending: true}, GoIdle, true},
		{"notification runs while awaiting an answer", DrainInputs{AwaitingAnswer: true, NotificationsPending: true}, RunNotification, true},
		{"awaiting an answer holds a deferred continuation", DrainInputs{AwaitingAnswer: true, HaveDeferredCont: true}, GoIdle, true},
		{"image-only entry runs", DrainInputs{Queued: image.Runnable()}, RunQueued, false},
		{"skill-only entry runs", DrainInputs{Queued: skill.Runnable()}, RunQueued, false},
		{"skill-only entry runs while awaiting", DrainInputs{Awaiting: true, Queued: skill.Runnable()}, RunQueued, true},
		{"skill-only entry outranks a notification", DrainInputs{NotificationsPending: true, Queued: Input[string]{SkillNames: []string{"a", "b"}}.Runnable()}, RunQueued, false},
		{"command-only entry runs", DrainInputs{Queued: command.Runnable()}, RunQueued, false},
		{"command-only entry runs while awaiting", DrainInputs{Awaiting: true, Queued: command.Runnable()}, RunQueued, true},
		{"command-only entry outranks a notification", DrainInputs{NotificationsPending: true, Queued: Input[string]{CommandNames: []string{"a", "b"}}.Runnable()}, RunQueued, false},
		{"command-only entry outranks a deferred continuation", DrainInputs{HaveDeferredCont: true, Queued: command.Runnable()}, RunQueued, true},
		{"queued entry runs while awaiting an answer", DrainInputs{AwaitingAnswer: true, Queued: text.Runnable()}, RunQueued, true},
		{"carrier outranks a notification", DrainInputs{NotificationsPending: true, Queued: carrier.Runnable()}, RunQueued, false},
		{"parked steering with a notification goes idle", DrainInputs{NotificationsPending: true, SteeringParked: true}, GoIdle, true},
		{"queued text runs behind parked steering", DrainInputs{Queued: text.Runnable(), SteeringParked: true}, RunQueued, true},
		{"parked steering holds a deferred continuation", DrainInputs{HaveDeferredCont: true, SteeringParked: true}, GoIdle, true},
		{"accepted start holds notifications", DrainInputs{StartWaiting: true, NotificationsPending: true}, GoIdle, true},
		{"accepted start holds a deferred continuation", DrainInputs{HaveDeferredCont: true, StartWaiting: true}, GoIdle, true},
		{"claimed input runs before an accepted start", DrainInputs{StartWaiting: true, Queued: text.Runnable()}, RunQueued, false},
		{"stopped input holds notifications", DrainInputs{HookStoppedInput: true, NotificationsPending: true}, GoIdle, true},
		{"hook stop holds a deferred continuation", DrainInputs{HaveDeferredCont: true, HookStoppedInput: true}, GoIdle, true},
		{"claimed input runs after a hook stop", DrainInputs{HookStoppedInput: true, Queued: text.Runnable()}, RunQueued, false},
		{"an unanswered ask holds a deferred continuation", DrainInputs{Awaiting: true, HaveDeferredCont: true}, GoIdle, true},
		{"notification runs ahead of a deferred continuation", DrainInputs{HaveDeferredCont: true, NotificationsPending: true}, RunNotification, true},
		{"notification runs", DrainInputs{NotificationsPending: true}, RunNotification, false},
		{"nothing pending arms the goal gate", DrainInputs{}, ArmGoalGate, false},
		{"deferred continuation runs after a notification turn", DrainInputs{RanNotification: true, HaveDeferredCont: true}, RunDeferredContInline, true},
		{"notification turn with nothing deferred goes idle", DrainInputs{RanNotification: true}, GoIdle, true},
		{"notification turn does not run another notification", DrainInputs{RanNotification: true, NotificationsPending: true}, GoIdle, true},
		{"notification turn with an awaited answer holds a deferred continuation", DrainInputs{AwaitingAnswer: true, RanNotification: true, HaveDeferredCont: true}, GoIdle, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SelectDrainNextAction(tc.in)
			if got.Action != tc.want || got.SkipGoalGate != tc.skip {
				t.Fatalf("SelectDrainNextAction(%+v) = (%v,%v), want (%v,%v)", tc.in, got.Action, got.SkipGoalGate, tc.want, tc.skip)
			}
		})
	}
}

func TestSelectDrainNextActionTailPermissions(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name                   string
		in                     DrainInputs
		holdGoalOnQuietYield   bool
		driveDelegateAttention bool
		runContinuationInline  bool
	}{
		{"goal gate permits delegate attention and inline continuation", DrainInputs{}, false, true, true},
		{"deferred continuation permits quiet yield and inline continuation", DrainInputs{HaveDeferredCont: true}, true, true, true},
		{"notification before a deferred continuation may still hold the goal", DrainInputs{HaveDeferredCont: true, NotificationsPending: true}, true, false, false},
		{"notification turn after a deferred continuation allows inline continuation", DrainInputs{RanNotification: true, HaveDeferredCont: true}, true, false, true},
		{"notification turn without deferred work may hold the goal", DrainInputs{RanNotification: true}, true, false, false},
		{"notification action does not drive delegate attention or run inline", DrainInputs{NotificationsPending: true}, false, false, false},
		{"awaited answer notification action does not drive delegate attention", DrainInputs{AwaitingAnswer: true, HaveDeferredCont: true, NotificationsPending: true}, false, false, false},
		{"queued entry preempts tail permissions", DrainInputs{HaveDeferredCont: true, Queued: true}, false, false, false},
		{"unanswered ask blocks quiet yield and delegate attention", DrainInputs{Awaiting: true, HaveDeferredCont: true}, false, false, false},
		{"unanswered ask holds notifications and delegate attention", DrainInputs{Awaiting: true, NotificationsPending: true}, false, false, false},
		{"awaited answer blocks quiet yield and inline continuation but drives delegate attention", DrainInputs{AwaitingAnswer: true, HaveDeferredCont: true}, false, true, false},
		{"hook stop blocks quiet yield and inline continuation but drives delegate attention", DrainInputs{HookStoppedInput: true, HaveDeferredCont: true}, false, true, false},
		{"hook stop drives delegate attention ahead of notifications", DrainInputs{HookStoppedInput: true, NotificationsPending: true}, false, true, false},
		{"parked steering blocks quiet yield, delegate attention, and inline continuation", DrainInputs{HaveDeferredCont: true, SteeringParked: true}, false, false, false},
		{"accepted start allows quiet yield and delegate attention but blocks inline continuation", DrainInputs{HaveDeferredCont: true, StartWaiting: true}, true, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SelectDrainNextAction(tc.in)
			if got.HoldGoalOnQuietYield != tc.holdGoalOnQuietYield ||
				got.DriveDelegateAttention != tc.driveDelegateAttention ||
				got.RunContinuationInline != tc.runContinuationInline {
				t.Fatalf("SelectDrainNextAction(%+v) tail permissions = (%v,%v,%v), want (%v,%v,%v)",
					tc.in, got.HoldGoalOnQuietYield, got.DriveDelegateAttention, got.RunContinuationInline,
					tc.holdGoalOnQuietYield, tc.driveDelegateAttention, tc.runContinuationInline)
			}
		})
	}
}

func TestDrainInputsConsultsNotifications(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   DrainInputs
		want bool
	}{
		{"plain turn consults", DrainInputs{}, true},
		{"awaited answer consults", DrainInputs{AwaitingAnswer: true}, true},
		{"deferred continuation consults", DrainInputs{HaveDeferredCont: true}, true},
		{"hook stop consults", DrainInputs{HookStoppedInput: true}, true},
		{"accepted start consults", DrainInputs{StartWaiting: true}, true},
		{"parked steering consults", DrainInputs{SteeringParked: true}, true},
		{"queued entry skips", DrainInputs{Queued: true}, false},
		{"queued entry while awaiting an answer skips", DrainInputs{AwaitingAnswer: true, Queued: true}, false},
		{"unanswered ask skips", DrainInputs{Awaiting: true}, false},
		{"notification turn skips", DrainInputs{RanNotification: true}, false},
		{"unanswered ask with an awaited answer skips", DrainInputs{Awaiting: true, AwaitingAnswer: true}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.in.ConsultsNotifications(); got != tc.want {
				t.Fatalf("DrainInputs(%+v).ConsultsNotifications() = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestSelectDrainNextActionTreatsFileOnlyQueuedInputAsQueued(t *testing.T) {
	t.Parallel()
	entry := Input[string]{Files: []schema.AttachedFile{{}}}
	in := DrainInputs{Queued: entry.Runnable(), NotificationsPending: true}
	if action := SelectDrainNextAction(in).Action; action != RunQueued {
		t.Fatalf("file-only queued input: action = %v, want RunQueued", action)
	}
	entry.Files = nil
	in.Queued = entry.Runnable()
	if action := SelectDrainNextAction(in).Action; action != RunNotification {
		t.Fatalf("empty queued input: action = %v, want RunNotification", action)
	}
}
