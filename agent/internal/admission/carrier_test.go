package admission

import (
	"testing"

	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/appwire"
)

func carrierPending(id, turnID, method, state string) appwire.PendingMutation {
	return appwire.PendingMutation{ClientMutationID: id, TurnID: turnID, Method: method, ExecutionState: state}
}

func carrierSteer(id, turnID string) appwire.PendingMutation {
	return carrierPending(id, turnID, mutationstore.MethodSteer, "accepted")
}

func carrierSingleSnapshot(pending appwire.PendingMutation) *mutationstore.Snapshot {
	return &mutationstore.Snapshot{
		PendingExecutions: mutationstore.PendingExecutions{pending.ClientMutationID: pending},
		SteeringOrder:     []string{pending.ClientMutationID},
	}
}

func carrierSteerSnapshot(mutate func(*mutationstore.Snapshot)) *mutationstore.Snapshot {
	snapshot := carrierSingleSnapshot(carrierSteer("steer", "turn_m1"))
	mutate(snapshot)
	return snapshot
}

func carrierWaitingStartSnapshot(startState, steerTurnID, steerMethod string) *mutationstore.Snapshot {
	return &mutationstore.Snapshot{
		PendingExecutions: mutationstore.PendingExecutions{
			"start": carrierPending("start", "turn_m2", mutationstore.MethodStart, startState),
			"steer": carrierPending("steer", steerTurnID, steerMethod, "accepted"),
		},
		SteeringOrder: []string{"steer"},
	}
}

func TestSteeringCarrierRailOpen(t *testing.T) {
	t.Parallel()
	cases := []struct {
		label    string
		snapshot *mutationstore.Snapshot
		want     bool
	}{
		{label: "unused rail", snapshot: &mutationstore.Snapshot{}, want: true},
		{label: "interrupt fence", snapshot: &mutationstore.Snapshot{InterruptFence: &mutationstore.InterruptFence{}}, want: false},
		{label: "steering hold", snapshot: &mutationstore.Snapshot{SteeringHeld: true}, want: false},
		{
			label:    "accepted start reserved in the active slot",
			snapshot: &mutationstore.Snapshot{ActiveTurnID: "turn_m1", PendingExecutions: mutationstore.PendingExecutions{"start": carrierPending("start", "turn_m1", mutationstore.MethodStart, "accepted")}},
			want:     true,
		},
		{
			label:    "claimed start owns the active slot",
			snapshot: &mutationstore.Snapshot{ActiveTurnID: "turn_m1", PendingExecutions: mutationstore.PendingExecutions{"start": carrierPending("start", "turn_m1", mutationstore.MethodStart, "claimed")}},
			want:     false,
		},
		{label: "unrelated active turn", snapshot: &mutationstore.Snapshot{ActiveTurnID: "turn_m1"}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			t.Parallel()
			if got := SteeringCarrierRailOpen(tc.snapshot); got != tc.want {
				t.Fatalf("SteeringCarrierRailOpen() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestClaimableSteeringCarrier(t *testing.T) {
	t.Parallel()
	cases := []struct {
		label         string
		snapshot      *mutationstore.Snapshot
		inFlight      map[string]string
		parked        bool
		noStartRunner bool
		askPending    bool
		wantID        string
		wantTurnID    string
	}{
		{
			label:    "no pending steering",
			snapshot: &mutationstore.Snapshot{},
		},
		{
			label:    "interrupt fence closes the rail",
			snapshot: carrierSteerSnapshot(func(snapshot *mutationstore.Snapshot) { snapshot.InterruptFence = &mutationstore.InterruptFence{} }),
		},
		{
			label:    "steering hold closes the rail",
			snapshot: carrierSteerSnapshot(func(snapshot *mutationstore.Snapshot) { snapshot.SteeringHeld = true }),
		},
		{
			label:    "occupied active slot closes the rail",
			snapshot: carrierSteerSnapshot(func(snapshot *mutationstore.Snapshot) { snapshot.ActiveTurnID = "turn_m2" }),
		},
		{
			label: "skips missing non-accepted unowned and in-flight entries",
			snapshot: &mutationstore.Snapshot{
				PendingExecutions: mutationstore.PendingExecutions{
					"claimed": carrierPending("claimed", "turn_m2", mutationstore.MethodSteer, "claimed"),
					"empty":   carrierPending("empty", "", mutationstore.MethodSteer, "accepted"),
					"flight":  carrierSteer("flight", "turn_m4"),
					"message": carrierPending("message", "turn_m5", mutationstore.MethodSessionMessage, "accepted"),
					"picked":  carrierSteer("picked", "turn_m6"),
					"later":   carrierSteer("later", "turn_m7"),
				},
				SteeringOrder: []string{"missing", "claimed", "empty", "flight", "message", "picked", "later"},
			},
			inFlight:   map[string]string{"flight": ""},
			askPending: true,
			wantID:     "picked",
			wantTurnID: "turn_m6",
		},
		{
			label:      "session message carries when no question is pending",
			snapshot:   carrierSingleSnapshot(carrierPending("message", "turn_m1", mutationstore.MethodSessionMessage, "accepted")),
			wantID:     "message",
			wantTurnID: "turn_m1",
		},
		{
			label: "daemon steering carries when no client steer is eligible",
			snapshot: func() *mutationstore.Snapshot {
				snapshot := carrierSingleSnapshot(carrierSteer("flight", "turn_m1"))
				snapshot.DaemonSteering = []mutationstore.DaemonSteering{{ID: "daemon", TurnID: "turn_m2", Text: "reminder"}}
				return snapshot
			}(),
			inFlight:   map[string]string{"flight": ""},
			wantID:     "daemon",
			wantTurnID: "turn_m2",
		},
	}
	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			t.Parallel()
			gotID, gotTurnID := ClaimableSteeringCarrier(tc.snapshot, tc.inFlight, tc.parked, tc.noStartRunner, tc.askPending)
			if gotID != tc.wantID || gotTurnID != tc.wantTurnID {
				t.Fatalf("ClaimableSteeringCarrier() = %q, %q, want %q, %q", gotID, gotTurnID, tc.wantID, tc.wantTurnID)
			}
		})
	}
}

func TestClaimableSteeringCarrierWaitingStarts(t *testing.T) {
	t.Parallel()
	cases := []struct {
		label         string
		snapshot      *mutationstore.Snapshot
		inFlight      map[string]string
		parked        bool
		noStartRunner bool
		wantID        string
		wantTurnID    string
	}{
		{
			label:    "waiting start blocks a later steer",
			snapshot: carrierWaitingStartSnapshot("accepted", "turn_m3", mutationstore.MethodSteer),
		},
		{
			label:         "no start runner lets the steer carry",
			snapshot:      carrierWaitingStartSnapshot("accepted", "turn_m3", mutationstore.MethodSteer),
			noStartRunner: true,
			wantID:        "steer",
			wantTurnID:    "turn_m3",
		},
		{
			label:      "earlier user steer goes ahead of the start",
			snapshot:   carrierWaitingStartSnapshot("accepted", "turn_m1", mutationstore.MethodSteer),
			wantID:     "steer",
			wantTurnID: "turn_m1",
		},
		{
			label:    "in-flight earlier steer does not go ahead",
			snapshot: carrierWaitingStartSnapshot("accepted", "turn_m1", mutationstore.MethodSteer),
			inFlight: map[string]string{"steer": ""},
		},
		{
			label:    "parked steering does not go ahead",
			snapshot: carrierWaitingStartSnapshot("accepted", "turn_m1", mutationstore.MethodSteer),
			parked:   true,
		},
		{
			label:    "non-user steering does not go ahead",
			snapshot: carrierWaitingStartSnapshot("accepted", "turn_m1", mutationstore.MethodSessionMessage),
		},
		{
			label:    "incorporated start blocks a later steer",
			snapshot: carrierWaitingStartSnapshot("incorporated", "turn_m1", mutationstore.MethodSteer),
		},
		{
			label: "parked start does not block",
			snapshot: func() *mutationstore.Snapshot {
				snapshot := carrierWaitingStartSnapshot("accepted", "turn_m5", mutationstore.MethodSteer)
				snapshot.QueueHeld = true
				snapshot.InputQueue = []mutationstore.QueueEntry{{ClientMutationID: "queue", ID: "queue-1"}}
				snapshot.Journal = map[string]mutationstore.Record{"queue": {StableTurnID: "turn_m1"}}
				return snapshot
			}(),
			wantID:     "steer",
			wantTurnID: "turn_m5",
		},
	}
	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			t.Parallel()
			gotID, gotTurnID := ClaimableSteeringCarrier(tc.snapshot, tc.inFlight, tc.parked, tc.noStartRunner, false)
			if gotID != tc.wantID || gotTurnID != tc.wantTurnID {
				t.Fatalf("ClaimableSteeringCarrier() = %q, %q, want %q, %q", gotID, gotTurnID, tc.wantID, tc.wantTurnID)
			}
		})
	}
}

func TestSteeringWaitsAheadOf(t *testing.T) {
	t.Parallel()
	earlierSteer := carrierSteer("steer", "turn_m1")
	cases := []struct {
		label    string
		snapshot *mutationstore.Snapshot
		inFlight map[string]string
		parked   bool
		turnID   string
		want     bool
	}{
		{label: "unordered turn id", snapshot: carrierSingleSnapshot(earlierSteer), turnID: "legacy", want: false},
		{label: "earlier accepted user steer", snapshot: carrierSingleSnapshot(earlierSteer), turnID: "turn_m2", want: true},
		{label: "earlier promoted steer", snapshot: carrierSingleSnapshot(carrierPending("steer", "turn_m1", mutationstore.MethodPromote, "accepted")), turnID: "turn_m2", want: true},
		{label: "later steer", snapshot: carrierSingleSnapshot(carrierSteer("steer", "turn_m3")), turnID: "turn_m2", want: false},
		{label: "in-flight steer", snapshot: carrierSingleSnapshot(earlierSteer), inFlight: map[string]string{"steer": ""}, turnID: "turn_m2", want: false},
		{label: "unaccepted steer", snapshot: carrierSingleSnapshot(carrierPending("steer", "turn_m1", mutationstore.MethodSteer, "claimed")), turnID: "turn_m2", want: false},
		{label: "non-user steer", snapshot: carrierSingleSnapshot(carrierPending("steer", "turn_m1", mutationstore.MethodSessionMessage, "accepted")), turnID: "turn_m2", want: false},
		{label: "parked rail", snapshot: carrierSingleSnapshot(earlierSteer), parked: true, turnID: "turn_m2", want: false},
		{
			label: "closed rail",
			snapshot: func() *mutationstore.Snapshot {
				snapshot := carrierSingleSnapshot(earlierSteer)
				snapshot.InterruptFence = &mutationstore.InterruptFence{}
				return snapshot
			}(),
			turnID: "turn_m2",
		},
	}
	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			t.Parallel()
			if got := SteeringWaitsAheadOf(tc.snapshot, tc.inFlight, tc.parked, tc.turnID); got != tc.want {
				t.Fatalf("SteeringWaitsAheadOf() = %v, want %v", got, tc.want)
			}
		})
	}
	startSnapshot := carrierSingleSnapshot(earlierSteer)
	if !SteeringWaitsAheadOfStart(startSnapshot, nil, false, carrierPending("start", "turn_m2", mutationstore.MethodStart, "accepted")) {
		t.Fatal("SteeringWaitsAheadOfStart() = false for an accepted start behind an earlier steer, want true")
	}
	if SteeringWaitsAheadOfStart(startSnapshot, nil, false, carrierPending("start", "turn_m2", mutationstore.MethodStart, "incorporated")) {
		t.Fatal("SteeringWaitsAheadOfStart() = true for an incorporated start, want false")
	}
}
