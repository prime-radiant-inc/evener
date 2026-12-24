package agent

import (
	"cmp"
	"slices"
)

// retainClientMutationJournal bounds the settled history a snapshot carries.
// A record any live work still names (a pending execution, a queue entry, a
// budget reservation, the interrupt fence, pending steering or a recovery
// outcome) is kept whole, and so is one still in flight. Every other record
// has settled: it keeps only its replay answer, since nothing reads the
// request payload once a mutation settled and a retry is recognised by the
// payload hash, and only the newest clientMutationJournalRetention of them
// are kept.
func retainClientMutationJournal(snapshot *clientMutationSnapshot) {
	live := make(map[string]bool, len(snapshot.PendingExecutions)+len(snapshot.InputQueue)+len(snapshot.SteeringOrder))
	for id, pending := range snapshot.PendingExecutions {
		live[id] = true
		live[pending.ClientMutationID] = true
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

	var settled []clientMutationRecord
	for id, record := range snapshot.Journal {
		if live[id] || record.OperationState == clientMutationOperationInFlight {
			continue
		}
		if len(record.Payload) != 0 {
			record.Payload = nil
			snapshot.Journal[id] = record
		}
		settled = append(settled, record)
	}
	if len(settled) <= clientMutationJournalRetention {
		return
	}
	slices.SortFunc(settled, func(a, b clientMutationRecord) int {
		return cmp.Or(
			cmp.Compare(b.AcceptedRevision, a.AcceptedRevision),
			cmp.Compare(b.ClientMutationID, a.ClientMutationID),
		)
	})
	for _, record := range settled[clientMutationJournalRetention:] {
		delete(snapshot.Journal, record.ClientMutationID)
	}
}
