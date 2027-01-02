package admission

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/execsupport/fsatomic"
)

// queuePersistSubdir is the state-dir subdirectory holding one queue-snapshot
// file per session, mirroring agent/task.NewTaskStore's <stateDir>/tasks/<id>.json
// convention: queue mutations happen far more often than meta.json autosaves,
// so a small per-concern file keeps each write proportional to the queue.
const queuePersistSubdir = "queues"

// persistedQueues is the on-disk representation of a session's pending
// daemon-authored steering queue. Client input and steering live exclusively in
// the durable client-mutation snapshot.
type persistedQueues[Image any] struct {
	Steering []Steering[Image] `json:"steering,omitempty"`
}

// QueuesFilePath returns the path a session's daemon-steering snapshot lives at.
func QueuesFilePath(stateDir, id string) string {
	return filepath.Join(stateDir, queuePersistSubdir, id+".json")
}

// SaveQueues writes the given daemon steering queue to
// <stateDir>/queues/<id>.json durably and atomically. An empty slice removes
// the file instead of writing empty-array residue. A blank stateDir is a no-op.
func SaveQueues[Image any](stateDir, id string, steering []Steering[Image]) error {
	if stateDir == "" {
		return nil
	}
	path := QueuesFilePath(stateDir, id)
	if len(steering) == 0 {
		if err := fsatomic.Remove(path); err != nil {
			return fmt.Errorf("remove empty queue snapshot: %w", err)
		}
		return nil
	}
	if err := fsatomic.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create queues dir: %w", err)
	}
	data, err := json.Marshal(persistedQueues[Image]{Steering: steering})
	if err != nil {
		return fmt.Errorf("marshal queues: %w", err)
	}
	if err := fsatomic.Write(path, data, 0o600); err != nil {
		return fmt.Errorf("write queues file: %w", err)
	}
	return nil
}

// LoadQueues reads a session's persisted daemon steering snapshot. A missing
// file is not an error and returns a nil slice.
func LoadQueues[Image any](stateDir, id string) ([]Steering[Image], error) {
	if stateDir == "" {
		return nil, nil
	}
	data, err := os.ReadFile(QueuesFilePath(stateDir, id))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read queues: %w", err)
	}
	var snap persistedQueues[Image]
	if err := json.Unmarshal(data, &snap); err != nil {
		return nil, fmt.Errorf("unmarshal queues: %w", err)
	}
	return snap.Steering, nil
}

// TranscriptItems records which transcript rows exist for one client mutation.
type TranscriptItems struct {
	StableTurnID string
	User         bool
	Failure      bool
	// Steering reports whether the transcript holds a steering turn for the mutation.
	Steering bool
}

// SteeringOutcome is the terminal state the transcript's entry for a steer
// stands for: a steering turn was incorporated, a failure turn is a skill
// selection that could not be prepared. It is empty when neither is recorded.
func (items TranscriptItems) SteeringOutcome() string {
	switch {
	case items.Failure:
		return "failed"
	case items.Steering:
		return "incorporated"
	}
	return ""
}

// NoteTranscriptItem folds one recorded turn into what the transcript holds
// for each client mutation.
func NoteTranscriptItem(recorded map[string]TranscriptItems, turn schema.Turn) {
	if turn.ClientMutationID == "" {
		return
	}
	items := recorded[turn.ClientMutationID]
	items.StableTurnID = turn.StableTurnID
	switch turn.Kind {
	case schema.TurnUserInput:
		items.User = true
	case schema.TurnFailure:
		items.Failure = true
	case schema.TurnSteering:
		items.Steering = true
	}
	recorded[turn.ClientMutationID] = items
}

// ReadTranscriptItems scans a session's transcript file for client-mutation rows.
func ReadTranscriptItems(ctx context.Context, stateDir, sessionID string) (map[string]TranscriptItems, error) {
	recorded := map[string]TranscriptItems{}
	f, err := transcriptview.OpenTranscriptFile(schema.SessionTranscriptPath(stateDir, sessionID), stateDir)
	if errors.Is(err, os.ErrNotExist) {
		return recorded, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open transcript: %w", err)
	}
	defer func() { _ = f.Close() }()
	if _, err := transcript.Scan(ctx, f, transcript.DefaultMaxLineBytes, func(_ []byte, entry transcript.Entry) error {
		NoteTranscriptItem(recorded, entry.Turn)
		return nil
	}); err != nil {
		return nil, err
	}
	return recorded, nil
}

// ClientMutationReceipts returns settled mutation receipts for the requested
// IDs in order, omitting unknown, in-flight, and rejected records.
func ClientMutationReceipts(threadID string, snapshot mutationstore.Snapshot, ids []string) []appwire.MutationReceipt {
	receipts := make([]appwire.MutationReceipt, 0, len(ids))
	for _, id := range ids {
		record, ok := snapshot.Journal[id]
		if !ok {
			continue
		}
		switch record.OperationState {
		case mutationstore.OperationApplied, mutationstore.OperationTerminal:
			receipt := mutationstore.Receipt(threadID, record, appwire.MutationDispositionApplied, record.ProjectionState)
			if consumed := ConsumedMutationIDsFromResult(record.Result); len(consumed) > 0 {
				receipt.ConsumedClientMutationIDs = consumed
			}
			receipts = append(receipts, receipt)
		}
	}
	return receipts
}

// ConsumedMutationIDsFromResult recovers receipt.consumedClientMutationIds from
// a journaled drain, promote, or cancel response.
func ConsumedMutationIDsFromResult(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var envelope struct {
		Receipt appwire.MutationReceipt `json:"receipt"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil || len(envelope.Receipt.ConsumedClientMutationIDs) == 0 {
		return nil
	}
	return slices.Clone(envelope.Receipt.ConsumedClientMutationIDs)
}

// PendingSteeringActor names who wrote a pending steer. Another session's
// message has no actor: its source and frame name the sender.
func PendingSteeringActor(pending appwire.PendingMutation) schema.SessionActor {
	if pending.Method == mutationstore.MethodSessionMessage {
		return schema.SessionActor{}
	}
	return schema.SessionActor(pending.Actor)
}

// ActiveIncorporatedQueueMutation reports the active incorporated queue turn, if any.
func ActiveIncorporatedQueueMutation(snapshot *mutationstore.Snapshot) (string, appwire.PendingMutation, bool) {
	if snapshot.ActiveTurnID == "" {
		return "", appwire.PendingMutation{}, false
	}
	for id, pending := range snapshot.PendingExecutions {
		if pending.Method == mutationstore.MethodQueue &&
			pending.ExecutionState == "incorporated" &&
			pending.TurnID == snapshot.ActiveTurnID {
			return id, pending, true
		}
	}
	return "", appwire.PendingMutation{}, false
}

// QueueHeadTurnID reports the active turn ID owned by the queue head when it
// is reclaimable. Like QueueHeadClaimable, it refuses while an interrupt fence
// is active or a Stop holds the queue.
func QueueHeadTurnID(snapshot *mutationstore.Snapshot) (string, bool) {
	if len(snapshot.InputQueue) == 0 || snapshot.InterruptFence != nil || snapshot.QueueHeld {
		return "", false
	}
	record := snapshot.Journal[snapshot.InputQueue[0].ClientMutationID]
	if record.Method != mutationstore.MethodQueue ||
		record.StableTurnID == "" ||
		snapshot.ActiveTurnID != record.StableTurnID {
		return "", false
	}
	return record.StableTurnID, true
}

// QueueHeadClaimable reports whether the input queue head may be claimed under
// snapshot and steering.
func QueueHeadClaimable(snapshot *mutationstore.Snapshot, steering SteeringSample) bool {
	if len(snapshot.InputQueue) == 0 || snapshot.InterruptFence != nil || snapshot.QueueHeld {
		return false
	}
	if _, _, unfinished := ActiveIncorporatedQueueMutation(snapshot); unfinished {
		return false
	}
	head := snapshot.InputQueue[0]
	turnID := snapshot.Journal[head.ClientMutationID].StableTurnID
	return !mutationstore.QueueEntryReserved(snapshot, head.ID) &&
		(steering.NoStartRunner || !StartWaitsAheadOf(snapshot, turnID)) &&
		!SteeringWaitsAheadOf(snapshot, steering.InFlight, steering.Parked, turnID)
}

// StartWaitsAheadOf reports whether a turn/start waiting to be claimed goes
// before the queued message that reserved queuedTurnID.
func StartWaitsAheadOf(snapshot *mutationstore.Snapshot, queuedTurnID string) bool {
	queued, queuedOrdered := StartSequence(queuedTurnID)
	for _, pending := range snapshot.PendingExecutions {
		if !IsClaimableStartPending(pending) {
			continue
		}
		start, startOrdered := StartSequence(pending.TurnID)
		if pending.ExecutionState == "incorporated" || !queuedOrdered || !startOrdered || start < queued {
			return true
		}
	}
	return false
}

// ReadPersistedStatus reports the durable state of the named mutations from a
// session's store on disk.
func ReadPersistedStatus(stateDir, sessionID string, ids []string) ([]appwire.MutationReceipt, error) {
	if err := schema.ValidateSessionID(sessionID); err != nil {
		return nil, err
	}
	if stateDir == "" || len(ids) == 0 {
		return []appwire.MutationReceipt{}, nil
	}
	data, err := afero.ReadFile(afero.NewOsFs(), mutationstore.FilePath(stateDir, sessionID))
	if os.IsNotExist(err) {
		return []appwire.MutationReceipt{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read client mutation snapshot: %w", err)
	}
	snapshot, err := mutationstore.Decode(data, sessionID)
	if err != nil {
		return nil, err
	}
	return ClientMutationReceipts(sessionID, snapshot, ids), nil
}

// ReadPersistedProjection reports the queue and pending input a stopped
// session still owes its user without restoring or saving anything.
func ReadPersistedProjection(ctx context.Context, stateDir, sessionID string) (appwire.QueueState, []appwire.PendingMutation, error) {
	snapshot, incorporated, err := readSettledSnapshot(ctx, stateDir, sessionID)
	if err != nil {
		return appwire.QueueState{}, nil, err
	}
	maps.DeleteFunc(snapshot.PendingExecutions, func(id string, pending appwire.PendingMutation) bool {
		turnID, ok := incorporated[id]
		return pending.ExecutionState == "failureRecording" || ok && turnID == pending.TurnID
	})
	queue, pending := QueueProjection(snapshot)
	return queue, pending, nil
}

// ReadPersistedUnfinishedInput reports accepted messages a stopped session has
// not finished and whether a restored session would run any without user action.
func ReadPersistedUnfinishedInput(ctx context.Context, stateDir, sessionID string, allowIncorporated bool) (ids []string, runs bool, err error) {
	snapshot, _, err := readSettledSnapshot(ctx, stateDir, sessionID)
	if err != nil {
		return nil, false, err
	}
	if !allowIncorporated {
		for _, pending := range snapshot.PendingExecutions {
			if pending.ExecutionState == "incorporated" {
				return nil, false, nil
			}
		}
	}
	unfinished := make(map[string]bool, len(snapshot.PendingExecutions)+len(snapshot.InputQueue))
	for id := range snapshot.PendingExecutions {
		unfinished[id] = true
	}
	for _, entry := range snapshot.InputQueue {
		unfinished[entry.ClientMutationID] = true
	}
	return slices.Sorted(maps.Keys(unfinished)), UnfinishedInputRuns(&snapshot), nil
}

// UnfinishedInputRuns reports whether a settled snapshot contains unfinished
// input that a restored session would run without further user action.
func UnfinishedInputRuns(snapshot *mutationstore.Snapshot) bool {
	if _, _, ok := ActiveIncorporatedQueueMutation(snapshot); ok {
		return true
	}
	steering := SteeringSample{}
	if _, ok := QueueHeadTurnID(snapshot); ok || QueueHeadClaimable(snapshot, steering) {
		return true
	}
	for _, pending := range snapshot.PendingExecutions {
		if IsClaimableStartPending(pending) && !StartParked(snapshot, pending) {
			return true
		}
	}
	if !SteeringCarrierRailOpen(snapshot) {
		return false
	}
	id, _ := ClaimableSteeringCarrier(snapshot, steering.InFlight, steering.Parked, steering.NoStartRunner, false)
	_, accepted := snapshot.PendingExecutions[id]
	return accepted
}

func readSettledSnapshot(ctx context.Context, stateDir, sessionID string) (snapshot mutationstore.Snapshot, incorporated map[string]string, err error) {
	if err := schema.ValidateSessionID(sessionID); err != nil {
		return mutationstore.Snapshot{}, nil, err
	}
	snapshot, err = mutationstore.Load(afero.NewOsFs(), stateDir, sessionID)
	if err != nil {
		return mutationstore.Snapshot{}, nil, err
	}
	recorded := map[string]TranscriptItems{}
	for _, pending := range snapshot.PendingExecutions {
		if pending.ExecutionState != "incorporated" {
			if recorded, err = ReadTranscriptItems(ctx, stateDir, sessionID); err != nil {
				return mutationstore.Snapshot{}, nil, err
			}
			break
		}
	}
	incorporated = make(map[string]string, len(recorded))
	steeringOutcome := make(map[string]string)
	for id, items := range recorded {
		incorporated[id] = items.StableTurnID
		if outcome := items.SteeringOutcome(); outcome != "" {
			steeringOutcome[id] = outcome
		}
	}
	if err := ReconcileTranscript(&snapshot, incorporated, steeringOutcome); err != nil {
		return mutationstore.Snapshot{}, nil, err
	}
	unrecorded := func(string) string { return "" }
	if _, err := FinalizeInterrupt(&snapshot, sessionID, unrecorded, nil); err != nil {
		return mutationstore.Snapshot{}, nil, err
	}
	return snapshot, incorporated, nil
}

// ClientMutationInputIdentities validates a persisted snapshot and maps stable
// input turn IDs to their client mutation IDs.
func ClientMutationInputIdentities(data []byte, sessionID string) (map[string]string, error) {
	snapshot, err := mutationstore.Decode(data, sessionID)
	if err != nil {
		return nil, err
	}
	ids := map[string]string{}
	for id, entry := range snapshot.Journal {
		if entry.StableTurnID != "" && (entry.Method == mutationstore.MethodStart || entry.Method == mutationstore.MethodSteer || entry.Method == mutationstore.MethodPromote || entry.Method == mutationstore.MethodDrain || entry.Method == mutationstore.MethodQueue) {
			if previous := ids[entry.StableTurnID]; previous != "" && previous != id {
				return nil, fmt.Errorf("ambiguous mutation identity for %s", entry.StableTurnID)
			}
			ids[entry.StableTurnID] = id
		}
	}
	return ids, nil
}
