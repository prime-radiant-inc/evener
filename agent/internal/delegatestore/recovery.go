package delegatestore

import "fmt"

// RecoverRuns indexes every start by delegate and generation, including starts
// needed to recognize superseded attention claims. Only still-open generations
// enter the reconciliation order, in journal order.
func RecoverRuns[K comparable](events []Event, state State, key func(string, uint64) K) (map[K]RunTrigger, []K) {
	starts := make(map[K]RunTrigger)
	open := make([]K, 0)
	for _, event := range events {
		start := event.RunStarted
		if start == nil {
			continue
		}
		run := key(event.DelegateID, start.Generation)
		starts[run] = start.Trigger
		aggregate := state[event.DelegateID]
		if aggregate != nil && aggregate.CurrentRunOpen && aggregate.Generation == start.Generation {
			open = append(open, run)
		}
	}
	return starts, open
}

// StopAdmission returns the requested target and the state immediately before
// the stop changed the members' phases.
func StopAdmission(events []Event, requestSeq uint64) (string, State, error) {
	for i, event := range events {
		if event.Seq != requestSeq || event.Kind != EventDelegateSubtreeStopRequested || event.SubtreeStopRequested == nil {
			continue
		}
		target := event.SubtreeStopRequested.TargetDelegateID
		if target == "" {
			break
		}
		state, err := Fold(events[:i])
		if err != nil {
			return "", nil, fmt.Errorf("restore delegate stop %d admission: %w", requestSeq, err)
		}
		return target, state, nil
	}
	return "", nil, fmt.Errorf("restore delegate stop %d without request event", requestSeq)
}
