package admission

import (
	"slices"
	"strings"

	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/appwire"
)

// QueueProjection builds the queue in FIFO order and the client's pending input
// in mutation ID order from the same snapshot. Neither view borrows its input.
func QueueProjection(snapshot mutationstore.Snapshot) (appwire.QueueState, []appwire.PendingMutation) {
	entries := snapshot.InputQueue
	queue := appwire.QueueState{
		Depth:    len(entries),
		Revision: snapshot.QueueRevision,
		Actors:   QueueActors(entries),
	}
	if queue.Depth > 0 {
		queue.Preview = make([]string, queue.Depth)
		queue.IDs = queueIDs(entries)
		queue.ClientMutationIDs = QueueMutationIDs(entries)
		queue.Texts = make([]string, queue.Depth)
		queue.SkillNames = make([][]string, queue.Depth)
		queue.CommandNames = make([][]string, queue.Depth)
		queue.Mentions = make([][]appwire.InputMention, queue.Depth)
		queue.ImageCounts = make([]int, queue.Depth)
		queue.FileCounts = make([]int, queue.Depth)
	}
	pendingByID := make(map[string]appwire.PendingMutation, len(snapshot.PendingExecutions)+len(entries))
	for id, pending := range snapshot.PendingExecutions {
		if pending.ExecutionState == "incorporated" &&
			(pending.Method == mutationstore.MethodStart || pending.Method == mutationstore.MethodQueue) {
			continue
		}
		// Clients render this projection as the user's own unsent input.
		if pending.Method == mutationstore.MethodSessionMessage {
			continue
		}
		pending.QueueEntryIDs = append([]string(nil), pending.QueueEntryIDs...)
		pendingByID[id] = pending
	}
	for i, entry := range entries {
		queued := HydrateInput(entry.Input)
		queued.Files = entry.Files
		queue.Preview[i] = queued.PreviewLine()
		queue.Texts[i] = queued.Text
		queue.SkillNames[i] = queued.SkillNames
		queue.CommandNames[i] = queued.CommandNames
		queue.Mentions[i] = queued.Mentions
		queue.ImageCounts[i] = len(queued.Images)
		queue.FileCounts[i] = len(queued.Files)
		if _, exists := pendingByID[entry.ClientMutationID]; exists {
			continue
		}
		record := snapshot.Journal[entry.ClientMutationID]
		pendingByID[entry.ClientMutationID] = appwire.PendingMutation{
			Actor:            WireActor(record.Actor),
			ClientMutationID: entry.ClientMutationID,
			Method:           record.Method,
			Input:            entry.Input,
			ExecutionState:   record.ExecutionState,
			QueueEntryIDs:    []string{entry.ID},
			ProjectionState:  record.ProjectionState,
		}
	}
	queue.FileCounts = NonZeroFileCounts(queue.FileCounts)
	pending := make([]appwire.PendingMutation, 0, len(pendingByID))
	for id, mutation := range pendingByID {
		mutation.Input = mutationstore.CloneInput(mutation.Input)
		PendingFileInputMetadata(mutation.Input, snapshot.Journal[id].Files)
		pending = append(pending, mutation)
	}
	slices.SortFunc(pending, func(a, b appwire.PendingMutation) int {
		return strings.Compare(a.ClientMutationID, b.ClientMutationID)
	})
	return queue, pending
}

// QueueActors omits the actor column unless a manager contributed to the queue.
func QueueActors(entries []mutationstore.QueueEntry) []appwire.SessionActor {
	if !slices.ContainsFunc(entries, func(entry mutationstore.QueueEntry) bool { return entry.Actor.Kind == "manager" }) {
		return nil
	}
	actors := make([]appwire.SessionActor, len(entries))
	for i, entry := range entries {
		actors[i] = WireActor(entry.Actor)
	}
	return actors
}
