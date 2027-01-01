package agent

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
)

// ReadPersistedClientMutationStatus reports the durable state of the named
// mutations from a session's store on disk, for a client reconnecting to a daemon
// that does not hold the session. An absent store, or an ID it never journaled,
// yields no receipt for that ID.
func ReadPersistedClientMutationStatus(stateDir, sessionID string, ids []string) ([]appwire.MutationReceipt, error) {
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
	return clientMutationReceipts(sessionID, snapshot, ids), nil
}

// ReadPersistedClientMutationProjection reports the input a session still owes
// its user, from the files a stopped process left: the queue and the pending
// input a restore would project, without restoring or saving anything. Input
// the transcript already holds is not reported, whatever the store says of it.
//
// It answers for a session no process runs. A running daemon is the only
// authority over its own input, so the caller establishes the absence.
func ReadPersistedClientMutationProjection(ctx context.Context, stateDir, sessionID string) (appwire.QueueState, []appwire.PendingMutation, error) {
	snapshot, incorporated, err := readSettledClientMutationSnapshot(ctx, stateDir, sessionID)
	if err != nil {
		return appwire.QueueState{}, nil, err
	}
	// A failed input keeps its execution until its failure is recorded too. A
	// resume records the failure and never runs the input.
	maps.DeleteFunc(snapshot.PendingExecutions, func(id string, pending appwire.PendingMutation) bool {
		turnID, ok := incorporated[id]
		return pending.ExecutionState == "failureRecording" || ok && turnID == pending.TurnID
	})
	queue, pending := admission.QueueProjection(snapshot)
	return queue, pending, nil
}

// ReadPersistedUnfinishedInput reports the accepted messages a session has not
// finished, from the files a stopped process left: those still waiting and the
// one whose turn was cut off, by mutation ID in sorted order. runs is whether a
// restored session would take any of them up without anyone acting; what a Stop
// parked waits for its user.
//
// Like ReadPersistedClientMutationProjection, it answers for a session no
// process runs and saves nothing.
func ReadPersistedUnfinishedInput(ctx context.Context, stateDir, sessionID string) (ids []string, runs bool, err error) {
	return readPersistedUnfinishedInput(ctx, stateDir, sessionID, true)
}

// ReadPersistedUnstartedInput reports the accepted messages a stopped session
// has not finished when none of its turns had begun running before the process
// died. When an execution was already incorporated into a running turn, runs is
// false so an unattended crash restart without resume_killed_sessions_on_boot
// never re-executes a mid-flight turn.
func ReadPersistedUnstartedInput(ctx context.Context, stateDir, sessionID string) (ids []string, runs bool, err error) {
	return readPersistedUnfinishedInput(ctx, stateDir, sessionID, false)
}

func readPersistedUnfinishedInput(ctx context.Context, stateDir, sessionID string, allowIncorporated bool) (ids []string, runs bool, err error) {
	snapshot, _, err := readSettledClientMutationSnapshot(ctx, stateDir, sessionID)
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
	return slices.Sorted(maps.Keys(unfinished)), unfinishedInputRuns(&snapshot), nil
}

// unfinishedInputRuns asks the claim paths' own questions of a settled
// snapshot: a turn to finish, a start, a queue head, or a message to steer with.
func unfinishedInputRuns(snapshot *mutationstore.Snapshot) bool {
	if _, _, ok := activeIncorporatedQueueMutation(snapshot); ok {
		return true
	}
	// Nothing of a stopped session is in flight, and its daemon runs starts.
	steering := steeringSample{}
	if _, ok := clientMutationQueueHeadTurnID(snapshot); ok || queueHeadClaimable(snapshot, steering) {
		return true
	}
	for _, pending := range snapshot.PendingExecutions {
		if admission.IsClaimableStartPending(pending) && !admission.StartParked(snapshot, pending) {
			return true
		}
	}
	if !admission.SteeringCarrierRailOpen(snapshot) {
		return false
	}
	// Steering the daemon wrote itself is no accepted message.
	id, _ := admission.ClaimableSteeringCarrier(snapshot, steering.inFlight, steering.parked, steering.noStartRunner, false)
	_, accepted := snapshot.PendingExecutions[id]
	return accepted
}

// readSettledClientMutationSnapshot loads a stopped session's store and settles
// it as a restore would: against what the transcript holds, and with an
// accepted Stop finished. incorporated maps each mutation the transcript holds
// to its stable turn; it is empty when no execution needed the transcript.
func readSettledClientMutationSnapshot(ctx context.Context, stateDir, sessionID string) (snapshot mutationstore.Snapshot, incorporated map[string]string, err error) {
	if err := schema.ValidateSessionID(sessionID); err != nil {
		return mutationstore.Snapshot{}, nil, err
	}
	snapshot, err = mutationstore.Load(afero.NewOsFs(), stateDir, sessionID)
	if err != nil {
		return mutationstore.Snapshot{}, nil, err
	}
	recorded := map[string]clientMutationTranscriptItems{}
	for _, pending := range snapshot.PendingExecutions {
		// Only an execution the store has not settled needs the transcript's
		// word, and reading it costs the whole file.
		if pending.ExecutionState != "incorporated" {
			if recorded, err = readClientMutationTranscriptItems(ctx, stateDir, sessionID); err != nil {
				return mutationstore.Snapshot{}, nil, err
			}
			break
		}
	}
	incorporated = make(map[string]string, len(recorded))
	steeringOutcome := make(map[string]string)
	for id, items := range recorded {
		incorporated[id] = items.StableTurnID
		if outcome := items.steeringOutcome(); outcome != "" {
			steeringOutcome[id] = outcome
		}
	}
	if err := admission.ReconcileTranscript(&snapshot, incorporated, steeringOutcome); err != nil {
		return mutationstore.Snapshot{}, nil, err
	}
	// The input a Stop ended never runs, so it is not waiting. The steers and
	// claims the transcript decides are already settled above.
	unrecorded := func(string) string { return "" }
	if _, err := admission.FinalizeInterrupt(&snapshot, sessionID, unrecorded, nil); err != nil {
		return mutationstore.Snapshot{}, nil, err
	}
	return snapshot, incorporated, nil
}

func readClientMutationTranscriptItems(ctx context.Context, stateDir, sessionID string) (map[string]clientMutationTranscriptItems, error) {
	recorded := map[string]clientMutationTranscriptItems{}
	f, err := transcriptview.OpenTranscriptFile(schema.SessionTranscriptPath(stateDir, sessionID), stateDir)
	if errors.Is(err, os.ErrNotExist) {
		return recorded, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open transcript: %w", err)
	}
	defer func() { _ = f.Close() }()
	if _, err := transcript.Scan(ctx, f, transcript.DefaultMaxLineBytes, func(_ []byte, entry transcript.Entry) error {
		noteClientMutationTranscriptItem(recorded, entry.Turn)
		return nil
	}); err != nil {
		return nil, err
	}
	return recorded, nil
}

// ClientMutationInputIdentities validates a persisted snapshot and maps stable
// input turn IDs to their client mutation IDs. It reads only the supplied bytes;
// no pending work is resumed or changed.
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
