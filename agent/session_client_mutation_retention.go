package agent

// compactSettledClientMutationJournal sheds request payloads and prepared
// command output from settled records while keeping every receipt in the
// session's journal for the lifetime of the session. A record any live work
// still names (a pending execution, a queue entry, a budget reservation, the
// interrupt fence, pending steering or a recovery outcome) is kept whole, and
// so is one still in flight. Every other record has settled: a retry is
// recognised by its payload hash, and its whole answer stays, including the
// removed text of a turn/cancelQueued.
func compactSettledClientMutationJournal(snapshot *clientMutationSnapshot) {
	live := make(map[string]bool, len(snapshot.PendingExecutions)+len(snapshot.InputQueue)+len(snapshot.SteeringOrder))
	for id := range snapshot.PendingExecutions {
		live[id] = true
	}
	for _, entry := range snapshot.InputQueue {
		live[entry.ClientMutationID] = true
	}
	for id := range snapshot.BudgetReservations {
		live[id] = true
	}
	if snapshot.InterruptFence != nil {
		live[snapshot.InterruptFence.ClientMutationID] = true
	}
	for _, id := range snapshot.SteeringOrder {
		live[id] = true
	}
	for _, outcome := range snapshot.RecoveryOutcomes {
		live[outcome.ClientMutationID] = true
	}

	for id, record := range snapshot.Journal {
		if live[id] || record.OperationState == clientMutationOperationInFlight {
			continue
		}
		if record.Payload == nil && record.CommandPreparations == nil {
			continue
		}
		settlePeerMessagePayloadHash(&record)
		record.Payload = nil
		record.CommandPreparations = nil
		snapshot.Journal[id] = record
	}
}
