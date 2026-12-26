package agent

import (
	"cmp"
	"slices"
	"time"
)

// retainClientMutationJournal bounds the settled history a snapshot carries.
// A record any live work still names (a pending execution, a queue entry, a
// budget reservation, the interrupt fence, pending steering or a recovery
// outcome) is kept whole, and so is one still in flight. Every other record
// has settled. It is stamped with now the first time it is seen that way, and
// it loses its request payload and prepared command output, because a retry is
// recognised by the payload hash and prepared output belongs to an input that
// can still run. Its whole answer stays, including the removed text of a
// turn/cancelQueued: a client that lost the first reply recovers the user's
// words from the replay. A settled record is dropped once it is both older
// than clientMutationJournalKeepFor and outside the newest
// clientMutationJournalKeepNewest.
func retainClientMutationJournal(snapshot *clientMutationSnapshot, now time.Time) {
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

	type settledRecord struct {
		id string
		at time.Time
	}
	var settled []settledRecord
	for id, record := range snapshot.Journal {
		if live[id] || record.OperationState == clientMutationOperationInFlight {
			continue
		}
		if record.SettledAt.IsZero() {
			record.SettledAt = now.UTC().Truncate(time.Millisecond)
		}
		settlePeerMessagePayloadHash(&record)
		record.Payload = nil
		record.CommandPreparations = nil
		snapshot.Journal[id] = record
		settled = append(settled, settledRecord{id: id, at: record.SettledAt})
	}
	if len(settled) <= clientMutationJournalKeepNewest {
		return
	}
	slices.SortFunc(settled, func(a, b settledRecord) int {
		return cmp.Or(b.at.Compare(a.at), cmp.Compare(b.id, a.id))
	})
	for _, record := range settled[clientMutationJournalKeepNewest:] {
		if now.Sub(record.at) > clientMutationJournalKeepFor {
			delete(snapshot.Journal, record.id)
		}
	}
}
