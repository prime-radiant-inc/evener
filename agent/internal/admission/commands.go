package admission

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func PrepareQueue(
	snapshot *mutationstore.Snapshot,
	record *mutationstore.Record,
	params *appwire.TurnQueueParams,
	checkBudget func(*mutationstore.Snapshot) error,
) error {
	if len(params.Input) == 0 {
		mutationstore.Reject(record, appwire.InvalidParams("input is required"))
		return nil
	}
	if checkBudget != nil {
		if err := checkBudget(snapshot); err != nil {
			mutationstore.Reject(record, appwire.Conflict(err.Error()))
			return nil
		}
	}
	snapshot.NextQueueEntrySequence++
	entryID := fmt.Sprintf("queue_%d", snapshot.NextQueueEntrySequence)
	record.StableQueueEntryIDs = []string{entryID}
	// The turn id is the message's place among everything accepted.
	ReserveTurnID(snapshot, record)
	record.ExecutionState = "accepted"
	snapshot.BudgetReservations[params.ClientMutationID] = mutationstore.BudgetReservation{Slots: 1}
	return nil
}

func ApplyQueue(
	threadID string,
	snapshot *mutationstore.Snapshot,
	record *mutationstore.Record,
	params *appwire.TurnQueueParams,
	response *appwire.TurnQueueResponse,
) error {
	*response = appwire.TurnQueueResponse{Receipt: mutationstore.Receipt(threadID, *record, appwire.MutationDispositionApplied, mutationstore.AcceptedProjection(record.Method))}
	result, marshalErr := json.Marshal(response)
	if marshalErr != nil {
		return marshalErr
	}
	// Queueing another message is re-engaging: release the wait.
	snapshot.QueueHeld = false
	// Re-engaging releases the parked steer too (issue #174).
	snapshot.SteeringHeld = false
	snapshot.InputQueue = append(snapshot.InputQueue, mutationstore.QueueEntry{
		Actor:            record.Actor,
		ID:               record.StableQueueEntryIDs[0],
		ClientMutationID: record.ClientMutationID,
		Input:            mutationstore.CloneInput(params.Input),
		Files:            slices.Clone(record.Files),
	})
	snapshot.QueueRevision++
	mutationstore.ApplyRecord(record, result, mutationstore.AcceptedProjection(record.Method))
	return nil
}

func PrepareSteer(
	snapshot *mutationstore.Snapshot,
	record *mutationstore.Record,
	params *appwire.TurnSteerParams,
) error {
	if len(params.Input) == 0 {
		mutationstore.Reject(record, appwire.InvalidParams("input is required"))
		return nil
	}
	// Steering is the user speaking again, so it re-engages a turn a Stop
	// parked: both holds release (lifecycle ruling 2026-11-09, issue #191).
	// Clearing SteeringHeld is what lets the carrier run the steer at all;
	// clearing QueueHeld is what unparks the messages the Stop left behind.
	// A second steer while held therefore releases the first too: new user
	// activity re-engages the parked rail rather than inheriting its hold.
	snapshot.QueueHeld = false
	snapshot.SteeringHeld = false
	ReserveTurnID(snapshot, record)
	record.ExecutionState = "accepted"
	return nil
}

func ApplySteer(
	threadID string,
	snapshot *mutationstore.Snapshot,
	record *mutationstore.Record,
	params *appwire.TurnSteerParams,
	response *appwire.TurnSteerResponse,
) error {
	*response = appwire.TurnSteerResponse{Receipt: mutationstore.Receipt(threadID, *record, appwire.MutationDispositionApplied, mutationstore.AcceptedProjection(record.Method))}
	result, marshalErr := json.Marshal(response)
	if marshalErr != nil {
		return marshalErr
	}
	AddPendingSteering(snapshot, record, params.Input)
	mutationstore.ApplyRecord(record, result, mutationstore.AcceptedProjection(record.Method))
	return nil
}

func WireActor(actor schema.SessionActor) appwire.SessionActor {
	if actor.Kind == "" {
		actor.Kind = "human"
	} // transcripts predating actor metadata
	return appwire.SessionActor(actor)
}

func ReservedTurns(snapshot *mutationstore.Snapshot) uint64 {
	var reserved uint64
	for _, reservation := range snapshot.BudgetReservations {
		reserved += reservation.Slots
	}
	return reserved
}

func ReserveTurnID(snapshot *mutationstore.Snapshot, record *mutationstore.Record) {
	snapshot.NextTurnSequence++
	record.StableTurnID = appwire.ClientMutationTurnID(snapshot.NextTurnSequence)
}

func AddPendingSteering(snapshot *mutationstore.Snapshot, record *mutationstore.Record, input []appwire.InputItem) {
	addPendingSteeringAs(snapshot, record, input, record.Actor)
}

func addPendingSteeringAs(snapshot *mutationstore.Snapshot, record *mutationstore.Record, input []appwire.InputItem, actor schema.SessionActor) {
	snapshot.PendingExecutions[record.ClientMutationID] = appwire.PendingMutation{
		Actor:            WireActor(actor),
		ClientMutationID: record.ClientMutationID,
		Method:           record.Method,
		Input:            mutationstore.CloneInput(input),
		ExecutionState:   "accepted",
		TurnID:           record.StableTurnID,
		QueueEntryIDs:    slices.Clone(record.StableQueueEntryIDs),
		ProjectionState:  mutationstore.AcceptedProjection(record.Method),
	}
	snapshot.SteeringOrder = append(snapshot.SteeringOrder, record.ClientMutationID)
}

func queueIDs(entries []mutationstore.QueueEntry) []string {
	ids := make([]string, len(entries))
	for i, entry := range entries {
		ids[i] = entry.ID
	}
	return ids
}

// QueueMutationIDs is queueIDs' counterpart
// for the CLIENT's own identity on each entry (ClientMutationID), rather than
// the daemon-minted stable queue-entry id: it names entries by the identity a
// client's own optimistic record was enqueued under.
func QueueMutationIDs(entries []mutationstore.QueueEntry) []string {
	ids := make([]string, len(entries))
	for i, entry := range entries {
		ids[i] = entry.ClientMutationID
	}
	return ids
}

// IsSentSteering reports whether a mutation puts words a person sent on the
// steering rail.
func IsSentSteering(method string) bool {
	return method == mutationstore.MethodSteer || method == mutationstore.MethodDrain || method == mutationstore.MethodPromote
}

// QueueResponseFromRecord replays the stored result with the journal's stable
// queue IDs and current projection state.
func QueueResponseFromRecord(threadID string, record mutationstore.Record, disposition appwire.MutationDisposition) (appwire.TurnQueueResponse, error) {
	var response appwire.TurnQueueResponse
	if len(record.Result) != 0 {
		if err := json.Unmarshal(record.Result, &response); err != nil {
			return appwire.TurnQueueResponse{}, fmt.Errorf("decode queue mutation result: %w", err)
		}
	}
	response.Receipt.ClientMutationID = record.ClientMutationID
	response.Receipt.Disposition = disposition
	response.Receipt.ThreadID = threadID
	response.Receipt.QueueEntryIDs = append([]string(nil), record.StableQueueEntryIDs...)
	response.Receipt.ProjectionState = record.ProjectionState
	return response, nil
}

// AppendSelectedCommands keeps original input in its own content part. Bodies
// are recorded on the same turn, so restore delivers data, not new invocations.
func AppendSelectedCommands(message llm.Message, input *schema.CommandInputRecord, bodies []string) llm.Message {
	if input == nil {
		return message
	}
	for _, body := range bodies {
		if strings.TrimSpace(body) != "" {
			message.Content = append(message.Content, llm.ContentPart{Kind: llm.ContentText, Text: "\n\n" + body})
		}
	}
	if strings.TrimSpace(message.Text()) == "" {
		message.Content = append(message.Content, llm.ContentPart{Kind: llm.ContentText, Text: "[command selection: " + strings.Join(input.Names, ", ") + "]"})
	}
	return message
}
