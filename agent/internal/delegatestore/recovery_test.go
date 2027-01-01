package delegatestore

import (
	"fmt"
	"maps"
	"slices"
	"testing"
)

func recoveryRunID(id string, generation uint64) string {
	return fmt.Sprintf("%s/%d", id, generation)
}

func TestDelegateRunStartIndex(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		events []Event
		want   map[string]RunTrigger
	}{
		{name: "empty"},
		{
			name: "with RunStarted events",
			events: sequence(
				startedEvent("dlg_1", 1, TriggerAttention),
				startedEvent("dlg_2", 3, TriggerOwnerInput),
				Event{DelegateID: "dlg_1"},
			),
			want: map[string]RunTrigger{"dlg_1/1": TriggerAttention, "dlg_2/3": TriggerOwnerInput},
		},
		{
			name:   "no RunStarted events",
			events: sequence(createdEvent("dlg_1", ""), createdEvent("dlg_2", "")),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			index, _ := RecoverRuns(tc.events, nil, recoveryRunID)
			if !maps.Equal(index, tc.want) {
				t.Fatalf("start triggers = %v, want %v", index, tc.want)
			}
		})
	}
}

func TestDelegateOpenRunOrder(t *testing.T) {
	t.Parallel()
	starts := sequence(startedEvent("dlg_1", 1, TriggerInitial), startedEvent("dlg_2", 1, TriggerInitial))
	for _, tc := range []struct {
		name   string
		events []Event
		state  State
		want   []string
	}{
		{name: "empty", state: State{}},
		{
			name:   "with open runs",
			events: starts,
			state: State{
				"dlg_1": {CurrentRunOpen: true, Generation: 1},
				"dlg_2": {CurrentRunOpen: true, Generation: 1},
			},
			want: []string{"dlg_1/1", "dlg_2/1"},
		},
		{name: "skips closed runs", events: starts[:1], state: State{"dlg_1": {Generation: 1}}},
		{name: "skips nil aggregate", events: starts[:1], state: State{"dlg_1": nil}},
		{name: "skips mismatched generation", events: starts[:1], state: State{"dlg_1": {CurrentRunOpen: true, Generation: 2}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, order := RecoverRuns(tc.events, tc.state, recoveryRunID)
			if !slices.Equal(order, tc.want) {
				t.Fatalf("open runs = %v, want %v", order, tc.want)
			}
		})
	}
	t.Run("superseded start with pending terminal delivery", func(t *testing.T) {
		events := sequence(
			createdEvent("dlg_1", ""), createdEvent("dlg_2", ""),
			startedEvent("dlg_1", 1, TriggerAttention),
			preparedEvent("dlg_1", 1, reportedPacket("report")),
			finishedEvent("dlg_1", 1, OutcomeCompleted, DispositionReported, "dlg_1/delivery/1", nil),
			startedEvent("dlg_2", 1, TriggerInitial),
			startedEvent("dlg_1", 2, TriggerOwnerInput),
		)
		index, order := RecoverRuns(events, applyEvents(t, events...), recoveryRunID)
		want := map[string]RunTrigger{"dlg_1/1": TriggerAttention, "dlg_2/1": TriggerInitial, "dlg_1/2": TriggerOwnerInput}
		if !maps.Equal(index, want) || !slices.Equal(order, []string{"dlg_2/1", "dlg_1/2"}) {
			t.Fatalf("start triggers = %v, open runs = %v", index, order)
		}
	})
}

func TestStopAdmission(t *testing.T) {
	t.Parallel()
	events := sequence(
		createdEvent("dlg_a", ""), createdEvent("dlg_b", ""),
		startedEvent("dlg_b", 1, TriggerInitial),
		stopRequestedEvent("dlg_a"), stopRequestedEvent("dlg_b"),
		finishedEvent("dlg_b", 1, OutcomeStopped, DispositionTerminalError, "dlg_b/delivery/1", stoppedPacket()),
	)
	t.Run("state immediately before the matching request", func(t *testing.T) {
		target, state, err := StopAdmission(events, 5)
		if err != nil {
			t.Fatal(err)
		}
		if prior := state["dlg_a"]; prior == nil || prior.PendingStopSeq != 4 {
			t.Fatalf("earlier stop = %+v", prior)
		}
		run := state[target]
		if target != "dlg_b" || run == nil || run.PendingStopSeq != 0 || !run.CurrentRunOpen || run.Phase != PhaseRunning {
			t.Fatalf("target = %q, state = %+v", target, run)
		}
	})
	t.Run("missing request", func(t *testing.T) {
		if _, state, err := StopAdmission(events, 3); err == nil || state != nil {
			t.Fatalf("state = %v, error = %v", state, err)
		}
	})
	t.Run("invalid prefix", func(t *testing.T) {
		if _, state, err := StopAdmission(events[1:], 5); err == nil || state != nil {
			t.Fatalf("state = %v, error = %v", state, err)
		}
	})
}
