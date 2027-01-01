package admission

import (
	"testing"

	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/appwire"
)

func carrierPending(id, turnID, method, state string) appwire.PendingMutation {
	return appwire.PendingMutation{ClientMutationID: id, TurnID: turnID, Method: method, ExecutionState: state}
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
			label: "interrupt fence closes the rail",
			snapshot: &mutationstore.Snapshot{
				InterruptFence: &mutationstore.InterruptFence{},
				PendingExecutions: mutationstore.PendingExecutions{
					"steer": carrierPending("steer", "turn_m1", mutationstore.MethodSteer, "accepted"),
				},
				SteeringOrder: []string{"steer"},
			},
		},
		{
			label: "steering hold closes the rail",
			snapshot: &mutationstore.Snapshot{
				SteeringHeld: true,
				PendingExecutions: mutationstore.PendingExecutions{
					"steer": carrierPending("steer", "turn_m1", mutationstore.MethodSteer, "accepted"),
				},
				SteeringOrder: []string{"steer"},
			},
		},
		{
			label: "occupied active slot closes the rail",
			snapshot: &mutationstore.Snapshot{
				ActiveTurnID: "turn_m2",
				PendingExecutions: mutationstore.PendingExecutions{
					"steer": carrierPending("steer", "turn_m1", mutationstore.MethodSteer, "accepted"),
				},
				SteeringOrder: []string{"steer"},
			},
		},
		{
			label: "skips missing non-accepted unowned and in-flight entries",
			snapshot: &mutationstore.Snapshot{
				PendingExecutions: mutationstore.PendingExecutions{
					"claimed": carrierPending("claimed", "turn_m2", mutationstore.MethodSteer, "claimed"),
					"empty":   carrierPending("empty", "", mutationstore.MethodSteer, "accepted"),
					"flight":  carrierPending("flight", "turn_m4", mutationstore.MethodSteer, "accepted"),
					"message": carrierPending("message", "turn_m5", mutationstore.MethodSessionMessage, "accepted"),
					"picked":  carrierPending("picked", "turn_m6", mutationstore.MethodSteer, "accepted"),
					"later":   carrierPending("later", "turn_m7", mutationstore.MethodSteer, "accepted"),
				},
				SteeringOrder: []string{"missing", "claimed", "empty", "flight", "message", "picked", "later"},
			},
			inFlight:   map[string]string{"flight": ""},
			askPending: true,
			wantID:     "picked",
			wantTurnID: "turn_m6",
		},
		{
			label: "session message carries when no question is pending",
			snapshot: &mutationstore.Snapshot{
				PendingExecutions: mutationstore.PendingExecutions{
					"message": carrierPending("message", "turn_m1", mutationstore.MethodSessionMessage, "accepted"),
				},
				SteeringOrder: []string{"message"},
			},
			wantID:     "message",
			wantTurnID: "turn_m1",
		},
		{
			label: "daemon steering carries when no client steer is eligible",
			snapshot: &mutationstore.Snapshot{
				PendingExecutions: mutationstore.PendingExecutions{
					"flight": carrierPending("flight", "turn_m1", mutationstore.MethodSteer, "accepted"),
				},
				SteeringOrder:  []string{"flight"},
				DaemonSteering: []mutationstore.DaemonSteering{{ID: "daemon", TurnID: "turn_m2", Text: "reminder"}},
			},
			inFlight:   map[string]string{"flight": ""},
			wantID:     "daemon",
			wantTurnID: "turn_m2",
		},
		{
			label: "daemon steering without a reserved turn is skipped",
			snapshot: &mutationstore.Snapshot{
				DaemonSteering: []mutationstore.DaemonSteering{{ID: "daemon", Text: "reminder"}},
			},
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
			label: "waiting start blocks a later steer",
			snapshot: &mutationstore.Snapshot{
				PendingExecutions: mutationstore.PendingExecutions{
					"start": carrierPending("start", "turn_m2", mutationstore.MethodStart, "accepted"),
					"steer": carrierPending("steer", "turn_m3", mutationstore.MethodSteer, "accepted"),
				},
				SteeringOrder: []string{"steer"},
			},
		},
		{
			label: "no start runner lets the steer carry",
			snapshot: &mutationstore.Snapshot{
				PendingExecutions: mutationstore.PendingExecutions{
					"start": carrierPending("start", "turn_m2", mutationstore.MethodStart, "accepted"),
					"steer": carrierPending("steer", "turn_m3", mutationstore.MethodSteer, "accepted"),
				},
				SteeringOrder: []string{"steer"},
			},
			noStartRunner: true,
			wantID:        "steer",
			wantTurnID:    "turn_m3",
		},
		{
			label: "earlier user steer goes ahead of the start",
			snapshot: &mutationstore.Snapshot{
				PendingExecutions: mutationstore.PendingExecutions{
					"start": carrierPending("start", "turn_m2", mutationstore.MethodStart, "accepted"),
					"steer": carrierPending("steer", "turn_m1", mutationstore.MethodSteer, "accepted"),
				},
				SteeringOrder: []string{"steer"},
			},
			wantID:     "steer",
			wantTurnID: "turn_m1",
		},
		{
			label: "in-flight earlier steer does not go ahead",
			snapshot: &mutationstore.Snapshot{
				PendingExecutions: mutationstore.PendingExecutions{
					"start": carrierPending("start", "turn_m2", mutationstore.MethodStart, "accepted"),
					"steer": carrierPending("steer", "turn_m1", mutationstore.MethodSteer, "accepted"),
				},
				SteeringOrder: []string{"steer"},
			},
			inFlight: map[string]string{"steer": ""},
		},
		{
			label: "parked steering does not go ahead",
			snapshot: &mutationstore.Snapshot{
				PendingExecutions: mutationstore.PendingExecutions{
					"start": carrierPending("start", "turn_m2", mutationstore.MethodStart, "accepted"),
					"steer": carrierPending("steer", "turn_m1", mutationstore.MethodSteer, "accepted"),
				},
				SteeringOrder: []string{"steer"},
			},
			parked: true,
		},
		{
			label: "non-user steering does not go ahead",
			snapshot: &mutationstore.Snapshot{
				PendingExecutions: mutationstore.PendingExecutions{
					"start":   carrierPending("start", "turn_m2", mutationstore.MethodStart, "accepted"),
					"message": carrierPending("message", "turn_m1", mutationstore.MethodSessionMessage, "accepted"),
				},
				SteeringOrder: []string{"message"},
			},
		},
		{
			label: "incorporated start blocks a later steer",
			snapshot: &mutationstore.Snapshot{
				PendingExecutions: mutationstore.PendingExecutions{
					"start": carrierPending("start", "turn_m2", mutationstore.MethodStart, "incorporated"),
					"steer": carrierPending("steer", "turn_m1", mutationstore.MethodSteer, "accepted"),
				},
				SteeringOrder: []string{"steer"},
			},
		},
		{
			label: "parked start does not block",
			snapshot: &mutationstore.Snapshot{
				QueueHeld:  true,
				InputQueue: []mutationstore.QueueEntry{{ClientMutationID: "queue", ID: "queue-1"}},
				Journal: map[string]mutationstore.Record{
					"queue": {StableTurnID: "turn_m1"},
				},
				PendingExecutions: mutationstore.PendingExecutions{
					"start": carrierPending("start", "turn_m2", mutationstore.MethodStart, "accepted"),
					"steer": carrierPending("steer", "turn_m5", mutationstore.MethodSteer, "accepted"),
				},
				SteeringOrder: []string{"steer"},
			},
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
	snapshot := func(steer appwire.PendingMutation) *mutationstore.Snapshot {
		return &mutationstore.Snapshot{
			PendingExecutions: mutationstore.PendingExecutions{steer.ClientMutationID: steer},
			SteeringOrder:     []string{steer.ClientMutationID},
		}
	}
	cases := []struct {
		label    string
		snapshot *mutationstore.Snapshot
		inFlight map[string]string
		parked   bool
		turnID   string
		want     bool
	}{
		{label: "unordered turn id", snapshot: snapshot(carrierPending("steer", "turn_m1", mutationstore.MethodSteer, "accepted")), turnID: "legacy", want: false},
		{label: "earlier accepted user steer", snapshot: snapshot(carrierPending("steer", "turn_m1", mutationstore.MethodSteer, "accepted")), turnID: "turn_m2", want: true},
		{label: "earlier promoted steer", snapshot: snapshot(carrierPending("steer", "turn_m1", mutationstore.MethodPromote, "accepted")), turnID: "turn_m2", want: true},
		{label: "later steer", snapshot: snapshot(carrierPending("steer", "turn_m3", mutationstore.MethodSteer, "accepted")), turnID: "turn_m2", want: false},
		{label: "in-flight steer", snapshot: snapshot(carrierPending("steer", "turn_m1", mutationstore.MethodSteer, "accepted")), inFlight: map[string]string{"steer": ""}, turnID: "turn_m2", want: false},
		{label: "unaccepted steer", snapshot: snapshot(carrierPending("steer", "turn_m1", mutationstore.MethodSteer, "claimed")), turnID: "turn_m2", want: false},
		{label: "non-user steer", snapshot: snapshot(carrierPending("steer", "turn_m1", mutationstore.MethodSessionMessage, "accepted")), turnID: "turn_m2", want: false},
		{label: "parked rail", snapshot: snapshot(carrierPending("steer", "turn_m1", mutationstore.MethodSteer, "accepted")), parked: true, turnID: "turn_m2", want: false},
		{
			label: "closed rail",
			snapshot: func() *mutationstore.Snapshot {
				s := snapshot(carrierPending("steer", "turn_m1", mutationstore.MethodSteer, "accepted"))
				s.InterruptFence = &mutationstore.InterruptFence{}
				return s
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
	startSnapshot := &mutationstore.Snapshot{
		PendingExecutions: mutationstore.PendingExecutions{
			"steer": carrierPending("steer", "turn_m1", mutationstore.MethodSteer, "accepted"),
		},
		SteeringOrder: []string{"steer"},
	}
	if !SteeringWaitsAheadOfStart(startSnapshot, nil, false, carrierPending("start", "turn_m2", mutationstore.MethodStart, "accepted")) {
		t.Fatal("SteeringWaitsAheadOfStart() = false for an accepted start behind an earlier steer, want true")
	}
	if SteeringWaitsAheadOfStart(startSnapshot, nil, false, carrierPending("start", "turn_m2", mutationstore.MethodStart, "incorporated")) {
		t.Fatal("SteeringWaitsAheadOfStart() = true for an incorporated start, want false")
	}
}
