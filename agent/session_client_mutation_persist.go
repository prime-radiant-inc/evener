package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/execsupport/fsatomic"
)

const (
	clientMutationPersistSubdir   = "mutations"
	clientMutationSnapshotVersion = 1
)

type clientMutationWriteKind uint8

const (
	clientMutationWriteReservation clientMutationWriteKind = iota
	clientMutationWriteEffect
)

func clientMutationFilePath(stateDir, sessionID string) string {
	return filepath.Join(stateDir, clientMutationPersistSubdir, sessionID+".json")
}

func loadClientMutationSnapshotFS(fs afero.Fs, stateDir, sessionID string) (clientMutationSnapshot, error) {
	empty := newEmptyClientMutationSnapshot(sessionID)
	if stateDir == "" {
		return empty, nil
	}
	data, err := afero.ReadFile(fs, clientMutationFilePath(stateDir, sessionID))
	if os.IsNotExist(err) {
		return empty, nil
	}
	if err != nil {
		return clientMutationSnapshot{}, fmt.Errorf("read client mutation snapshot: %w", err)
	}
	snapshot, err := decodeClientMutationSnapshot(data, sessionID)
	if err != nil {
		return clientMutationSnapshot{}, err
	}
	// A note written before the write-path control strip can still carry
	// terminal controls. Normalizing at load covers every reader of the
	// authority at once (the session's store, the published committed cut, and
	// ReadCanonicalHumanNote), and the next commit persists the cleaned value.
	if snapshot.HumanNote != nil {
		cleaned := stripTextControls(*snapshot.HumanNote)
		snapshot.HumanNote = &cleaned
	}
	forgetRunningTurnNoOneOwns(&snapshot)
	if err := settleDeadReservations(&snapshot, sessionID, nil); err != nil {
		return clientMutationSnapshot{}, err
	}
	return snapshot, nil
}

func decodeClientMutationSnapshot(data []byte, sessionID string) (clientMutationSnapshot, error) {
	var snapshot clientMutationSnapshot
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&snapshot); err != nil {
		return clientMutationSnapshot{}, fmt.Errorf("decode client mutation snapshot: %w", err)
	}
	if err := rejectTrailingClientMutationJSON(decoder); err != nil {
		return clientMutationSnapshot{}, err
	}
	if err := validateClientMutationSnapshot(snapshot, sessionID); err != nil {
		return clientMutationSnapshot{}, fmt.Errorf("validate client mutation snapshot: %w", err)
	}
	return snapshot, nil
}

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
	data, err := afero.ReadFile(afero.NewOsFs(), clientMutationFilePath(stateDir, sessionID))
	if os.IsNotExist(err) {
		return []appwire.MutationReceipt{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read client mutation snapshot: %w", err)
	}
	snapshot, err := decodeClientMutationSnapshot(data, sessionID)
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
	// A failed input keeps its execution until its failure is recorded too. One
	// whose words the transcript does not hold is reported as input that ended:
	// a resume records it and never runs it.
	maps.DeleteFunc(snapshot.PendingExecutions, func(id string, pending appwire.PendingMutation) bool {
		turnID, ok := incorporated[id]
		return ok && turnID == pending.TurnID
	})
	queue, pending := clientMutationProjection(snapshot)
	return queue, pending, nil
}

// ReadPersistedUnfinishedInput reports the accepted messages a session has not
// finished, from the files a stopped process left: those still waiting and the
// one whose turn was cut off, by mutation ID in sorted order. runs is whether a
// restored session would take any of them up without anyone acting; what a Stop
// parked waits for its user. A turn that holds no accepted message goes on after
// a restore too (reclaimWakeTurn), but is no reason for one.
//
// Like ReadPersistedClientMutationProjection, it answers for a session no
// process runs and saves nothing.
func ReadPersistedUnfinishedInput(ctx context.Context, stateDir, sessionID string) (ids []string, runs bool, err error) {
	snapshot, _, err := readSettledClientMutationSnapshot(ctx, stateDir, sessionID)
	if err != nil {
		return nil, false, err
	}
	unfinished := map[string]bool{}
	for id := range snapshot.PendingExecutions {
		unfinished[id] = true
	}
	for _, entry := range snapshot.InputQueue {
		unfinished[entry.ClientMutationID] = true
	}
	steers, err := cutOffSteers(ctx, stateDir, sessionID, snapshot)
	if err != nil {
		return nil, false, err
	}
	for _, id := range steers {
		unfinished[id] = true
	}
	return slices.Sorted(maps.Keys(unfinished)), len(steers) != 0 || unfinishedInputRuns(&snapshot), nil
}

// cutOffSteers names the accepted messages that steer the turn a restore would let
// go on for them (reclaimWakeTurn). The store settles such a message once a turn
// has taken it, so only the transcript tells, and it is read only for a session
// that ever accepted one. Steering the daemon wrote itself is in no journal, and a
// turn whose answer is recorded has only its end left to do.
func cutOffSteers(ctx context.Context, stateDir, sessionID string, snapshot clientMutationSnapshot) ([]string, error) {
	steers := func(id string) bool {
		switch snapshot.Journal[id].Method {
		case clientMutationMethodSteer, clientMutationMethodPromote, clientMutationMethodDrain,
			clientMutationMethodSessionMessage, clientMutationMethodNotesHumanSet:
			return true
		}
		return false
	}
	if !slices.ContainsFunc(slices.Collect(maps.Keys(snapshot.Journal)), steers) {
		return nil, nil
	}
	var last lastExecution
	if err := scanSavedTurns(ctx, stateDir, sessionID, last.note); err != nil {
		return nil, err
	}
	if turnID := last.cutWakeTurn(); turnID == "" || stopEndsTurn(snapshot, turnID) || last.answered() {
		return nil, nil
	}
	return slices.DeleteFunc(last.steers, func(id string) bool { return !steers(id) }), nil
}

// unfinishedInputRuns asks the claim paths' own questions of a settled
// snapshot: a turn to finish, a start, a queue head, or a message to steer with.
func unfinishedInputRuns(snapshot *clientMutationSnapshot) bool {
	if _, _, ok := activeIncorporatedQueueMutation(snapshot); ok {
		return true
	}
	// Nothing of a stopped session is in flight, and its daemon runs starts.
	steering := steeringSample{}
	if _, ok := snapshot.queueHeadTurnID(); ok || queueHeadClaimable(snapshot, steering) {
		return true
	}
	for _, pending := range snapshot.PendingExecutions {
		if isClaimableStartPending(pending) && !startParked(snapshot, pending) {
			return true
		}
	}
	if !steeringCarrierRailOpen(snapshot) {
		return false
	}
	// Steering the daemon wrote itself is no accepted message.
	id, _ := claimableSteeringCarrier(snapshot, steering, false)
	_, accepted := snapshot.PendingExecutions[id]
	return accepted
}

// readSettledClientMutationSnapshot loads a stopped session's store and settles
// it as a restore would: against what the transcript holds, and with an
// accepted Stop finished. incorporated maps each mutation the transcript holds
// to its stable turn; it is empty when no execution needed the transcript.
func readSettledClientMutationSnapshot(ctx context.Context, stateDir, sessionID string) (snapshot clientMutationSnapshot, incorporated map[string]string, err error) {
	if err := schema.ValidateSessionID(sessionID); err != nil {
		return clientMutationSnapshot{}, nil, err
	}
	snapshot, err = loadClientMutationSnapshotFS(afero.NewOsFs(), stateDir, sessionID)
	if err != nil {
		return clientMutationSnapshot{}, nil, err
	}
	recorded := map[string]clientMutationTranscriptItems{}
	for _, pending := range snapshot.PendingExecutions {
		// Only an execution the store has not settled needs the transcript's
		// word, and reading it costs the whole file.
		if pending.ExecutionState != "incorporated" {
			if recorded, err = readClientMutationTranscriptItems(ctx, stateDir, sessionID); err != nil {
				return clientMutationSnapshot{}, nil, err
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
	if err := reconcileClientMutationsWithTranscript(&snapshot, incorporated, steeringOutcome); err != nil {
		return clientMutationSnapshot{}, nil, err
	}
	// The input a Stop ended never runs; a start among it is still owed its
	// record. The steers and claims the transcript decides are already settled
	// above.
	unrecorded := func(string) string { return "" }
	if _, err := finalizeClientMutationInterrupt(&snapshot, sessionID, unrecorded, nil); err != nil {
		return clientMutationSnapshot{}, nil, err
	}
	return snapshot, incorporated, nil
}

func readClientMutationTranscriptItems(ctx context.Context, stateDir, sessionID string) (map[string]clientMutationTranscriptItems, error) {
	recorded := map[string]clientMutationTranscriptItems{}
	if err := scanSavedTurns(ctx, stateDir, sessionID, func(turn schema.Turn) {
		noteClientMutationTranscriptItem(recorded, turn)
	}); err != nil {
		return nil, err
	}
	return recorded, nil
}

// scanSavedTurns shows visit every entry of a session's transcript in its order,
// none when there is no transcript.
func scanSavedTurns(ctx context.Context, stateDir, sessionID string, visit func(schema.Turn)) error {
	f, err := openTranscriptFile(schema.SessionTranscriptPath(stateDir, sessionID), stateDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open transcript: %w", err)
	}
	defer func() { _ = f.Close() }()
	_, err = transcript.Scan(ctx, f, transcript.DefaultMaxLineBytes, func(_ []byte, entry transcript.Entry) error {
		visit(entry.Turn)
		return nil
	})
	return err
}

// ClientMutationInputIdentities validates a persisted snapshot and maps stable
// input turn IDs to their client mutation IDs. It reads only the supplied bytes;
// no pending work is resumed or changed.
func ClientMutationInputIdentities(data []byte, sessionID string) (map[string]string, error) {
	snapshot, err := decodeClientMutationSnapshot(data, sessionID)
	if err != nil {
		return nil, err
	}
	ids := map[string]string{}
	for id, entry := range snapshot.Journal {
		if entry.StableTurnID != "" && (entry.Method == "turn/start" || entry.Method == "turn/steer" || entry.Method == "turn/promoteQueuedAsSteer" || entry.Method == "turn/drainAsSteer" || entry.Method == "turn/queue") {
			if previous := ids[entry.StableTurnID]; previous != "" && previous != id {
				return nil, fmt.Errorf("ambiguous mutation identity for %s", entry.StableTurnID)
			}
			ids[entry.StableTurnID] = id
		}
	}
	return ids, nil
}

// forgetRunningTurnNoOneOwns drops an ActiveTurnID that no pending turn/start
// or turn/queue names. A running turn does not survive the process that ran
// it: an id left behind by an ungraceful exit has nothing that can ever settle
// it, and every steering carrier and every turn the daemon starts for itself
// would wait behind it for the life of the session. An id
// a pending user turn still names is a different thing — that turn/start is
// reclaimed and re-run by restore, and it needs its compare-and-commit target
// intact. NextTurnSequence is deliberately untouched: ids stay monotonic
// across restarts.
//
// An id a pending STEER names is a steering-carrier claim the process died
// under (claimSteeringCarrierInput publishes the steer's reserved id before the
// carrier opens). Nothing re-runs a carrier by its id -- the steer is still
// pending and the next claim takes it afresh -- so the slot is released like
// any other orphan (#1342).
func forgetRunningTurnNoOneOwns(snapshot *clientMutationSnapshot) {
	if snapshot.ActiveTurnID == "" {
		return
	}
	for _, pending := range snapshot.PendingExecutions {
		if pending.TurnID == snapshot.ActiveTurnID &&
			(pending.Method == clientMutationMethodQueue || pending.Method == clientMutationMethodStart) {
			return
		}
	}
	snapshot.ActiveTurnID = ""
}

// save writes next in place of the saved snapshot and reports whether it did.
func (s *clientMutationStore) save(next clientMutationSnapshot, kind clientMutationWriteKind) (published bool, err error) {
	published, err = saveClientMutationSnapshotFS(s.fs, s.stateDir, s.sessionID, next, kind, s.faults)
	if published && !s.dirNamed && s.stateDir != "" {
		s.dirNamed = fsatomic.SyncDirFS(s.fs, s.stateDir) == nil
	}
	return published, err
}

func saveClientMutationSnapshotFS(
	fs afero.Fs,
	stateDir string,
	sessionID string,
	snapshot clientMutationSnapshot,
	kind clientMutationWriteKind,
	faults clientMutationFaults,
) (published bool, err error) {
	if stateDir == "" {
		return true, nil
	}
	if err := validateClientMutationSnapshot(snapshot, sessionID); err != nil {
		return false, fmt.Errorf("validate client mutation snapshot: %w", err)
	}
	data, err := json.Marshal(snapshot)
	if err != nil {
		return false, fmt.Errorf("marshal client mutation snapshot: %w", err)
	}

	path := clientMutationFilePath(stateDir, sessionID)
	dir := filepath.Dir(path)
	// The store confirms the name of dir (see save), not of those above it.
	if err := fsatomic.MkdirAllFS(fs, stateDir, 0o755); err != nil {
		return false, fmt.Errorf("create state dir: %w", err)
	}
	if err := fs.MkdirAll(dir, 0o755); err != nil {
		return false, fmt.Errorf("create client mutations dir: %w", err)
	}
	if kind == clientMutationWriteEffect && faults.BeforeEffectSnapshotRename != nil {
		if err := faults.BeforeEffectSnapshotRename(); err != nil {
			return false, err
		}
	}
	// A snapshot whose directory entry is not confirmed can be lost to the one
	// it replaced, or altogether when it is the session's first, which has none
	// to fall back on. The next save confirms the entry. Memory and file agree
	// meanwhile, so the save stands.
	if err := fsatomic.WriteFS(fs, path, data, 0o600); err != nil && !errors.Is(err, fsatomic.ErrPublished) {
		return false, fmt.Errorf("save client mutation snapshot: %w", err)
	}
	if kind == clientMutationWriteEffect && faults.AfterEffectSnapshotRename != nil {
		if err := faults.AfterEffectSnapshotRename(); err != nil {
			return true, err
		}
	}
	return true, nil
}

func newEmptyClientMutationSnapshot(sessionID string) clientMutationSnapshot {
	return clientMutationSnapshot{
		Version:            clientMutationSnapshotVersion,
		SessionID:          sessionID,
		Journal:            make(map[string]clientMutationRecord),
		BudgetReservations: make(map[string]clientMutationBudgetReservation),
		PendingExecutions:  make(clientMutationPendingExecutions),
	}
}

type clientMutationPendingExecutionJSON struct {
	Actor            appwire.SessionActor            `json:"actor,omitzero"`
	ClientMutationID string                          `json:"client_mutation_id"`
	Method           string                          `json:"method"`
	Input            []appwire.InputItem             `json:"input,omitempty"`
	ExecutionState   string                          `json:"execution_state"`
	TurnID           string                          `json:"turn_id,omitempty"`
	QueueEntryIDs    []string                        `json:"queue_entry_ids,omitempty"`
	ProjectionState  appwire.MutationProjectionState `json:"projection_state"`
}

type clientMutationErrorDataJSON struct {
	EvenerErrorInfo  appwire.ErrorInfo        `json:"evener_error_info"`
	ClientMutationID string                   `json:"client_mutation_id,omitempty"`
	MutationOutcome  appwire.MutationOutcome  `json:"mutation_outcome,omitempty"`
	RetryDisposition appwire.RetryDisposition `json:"retry_disposition,omitempty"`
	Cause            string                   `json:"cause,omitempty"`
}

type clientMutationRejectionJSON struct {
	Code    int                         `json:"code"`
	Message string                      `json:"message"`
	Data    clientMutationErrorDataJSON `json:"data"`
}

func (rejection clientMutationRejection) MarshalJSON() ([]byte, error) {
	return json.Marshal(clientMutationRejectionJSON{
		Code:    rejection.Code,
		Message: rejection.Message,
		Data: clientMutationErrorDataJSON{
			EvenerErrorInfo:  rejection.Data.EvenerErrorInfo,
			ClientMutationID: rejection.Data.ClientMutationID,
			MutationOutcome:  rejection.Data.MutationOutcome,
			RetryDisposition: rejection.Data.RetryDisposition,
			Cause:            rejection.Data.Cause,
		},
	})
}

func (rejection *clientMutationRejection) UnmarshalJSON(data []byte) error {
	var stored clientMutationRejectionJSON
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&stored); err != nil {
		return err
	}
	if err := rejectTrailingClientMutationJSON(decoder); err != nil {
		return err
	}
	*rejection = clientMutationRejection{
		Code:    stored.Code,
		Message: stored.Message,
		Data: appwire.ErrorData{
			EvenerErrorInfo:  stored.Data.EvenerErrorInfo,
			ClientMutationID: stored.Data.ClientMutationID,
			MutationOutcome:  stored.Data.MutationOutcome,
			RetryDisposition: stored.Data.RetryDisposition,
			Cause:            stored.Data.Cause,
		},
	}
	return nil
}

func (pending clientMutationPendingExecutions) MarshalJSON() ([]byte, error) {
	if pending == nil {
		return []byte("null"), nil
	}
	encoded := make(map[string]clientMutationPendingExecutionJSON, len(pending))
	for id, mutation := range pending {
		encoded[id] = clientMutationPendingExecutionJSON{
			Actor:            mutation.Actor,
			ClientMutationID: mutation.ClientMutationID,
			Method:           mutation.Method,
			Input:            mutation.Input,
			ExecutionState:   mutation.ExecutionState,
			TurnID:           mutation.TurnID,
			QueueEntryIDs:    mutation.QueueEntryIDs,
			ProjectionState:  mutation.ProjectionState,
		}
	}
	return json.Marshal(encoded)
}

func (pending *clientMutationPendingExecutions) UnmarshalJSON(data []byte) error {
	var encoded map[string]json.RawMessage
	decoder := json.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(&encoded); err != nil {
		return err
	}
	if err := rejectTrailingClientMutationJSON(decoder); err != nil {
		return err
	}
	if encoded == nil {
		*pending = nil
		return nil
	}
	decoded := make(clientMutationPendingExecutions, len(encoded))
	for id, raw := range encoded {
		var stored clientMutationPendingExecutionJSON
		entryDecoder := json.NewDecoder(bytes.NewReader(raw))
		entryDecoder.DisallowUnknownFields()
		if err := entryDecoder.Decode(&stored); err != nil {
			return fmt.Errorf("decode pending execution %q: %w", id, err)
		}
		if err := rejectTrailingClientMutationJSON(entryDecoder); err != nil {
			return fmt.Errorf("decode pending execution %q: %w", id, err)
		}
		decoded[id] = appwire.PendingMutation{
			Actor:            stored.Actor,
			ClientMutationID: stored.ClientMutationID,
			Method:           stored.Method,
			Input:            stored.Input,
			ExecutionState:   stored.ExecutionState,
			TurnID:           stored.TurnID,
			QueueEntryIDs:    stored.QueueEntryIDs,
			ProjectionState:  stored.ProjectionState,
		}
	}
	*pending = decoded
	return nil
}

func validateClientMutationSnapshot(snapshot clientMutationSnapshot, sessionID string) error {
	if snapshot.Version != clientMutationSnapshotVersion {
		return fmt.Errorf("unsupported version %d", snapshot.Version)
	}
	if snapshot.SessionID != sessionID {
		return fmt.Errorf("session ID %q does not match %q", snapshot.SessionID, sessionID)
	}
	if snapshot.Journal == nil {
		return errors.New("journal is missing")
	}
	if snapshot.BudgetReservations == nil {
		return errors.New("budget reservations are missing")
	}
	if snapshot.PendingExecutions == nil {
		return errors.New("pending executions are missing")
	}
	for id, record := range snapshot.Journal {
		if id == "" || record.ClientMutationID != id {
			return fmt.Errorf("journal key %q does not match record ID %q", id, record.ClientMutationID)
		}
		if record.Method == "" {
			return fmt.Errorf("client mutation %q has no method", id)
		}
		if len(record.Payload) == 0 {
			if record.OperationState == clientMutationOperationInFlight {
				return fmt.Errorf("in-flight client mutation %q has no payload", id)
			}
			if record.PayloadHash == "" {
				return fmt.Errorf("settled client mutation %q has no payload hash", id)
			}
		} else {
			if !json.Valid(record.Payload) {
				return fmt.Errorf("client mutation %q has an invalid payload", id)
			}
			sum := sha256.Sum256(record.Payload)
			if record.PayloadHash != hex.EncodeToString(sum[:]) {
				return fmt.Errorf("client mutation %q payload hash does not match payload", id)
			}
		}
		if record.AttemptGeneration == 0 {
			return fmt.Errorf("client mutation %q has no attempt generation", id)
		}
		if record.ExecutionState == "" {
			return fmt.Errorf("client mutation %q has no execution state", id)
		}
		seenCommands := make(map[string]bool, len(record.CommandPreparations))
		for _, prepared := range record.CommandPreparations {
			if prepared.Name == "" || seenCommands[prepared.Name] {
				return fmt.Errorf("client mutation %q has invalid command preparation name %q", id, prepared.Name)
			}
			seenCommands[prepared.Name] = true
			switch prepared.State {
			case "in_progress", "uncertain":
				if prepared.Body != "" {
					return fmt.Errorf("client mutation %q has command body without completed evidence", id)
				}
			case "completed":
			default:
				return fmt.Errorf("client mutation %q has invalid command preparation state %q", id, prepared.State)
			}
		}
		switch record.OperationState {
		case clientMutationOperationInFlight, clientMutationOperationApplied, clientMutationOperationTerminal:
			if record.Rejection != nil {
				return fmt.Errorf("client mutation %q has rejection outside rejected state", id)
			}
		case clientMutationOperationRejected:
			if record.Rejection == nil {
				return fmt.Errorf("rejected client mutation %q has no rejection", id)
			}
		default:
			return fmt.Errorf("client mutation %q has invalid operation state %q", id, record.OperationState)
		}
		switch record.ProjectionState {
		case appwire.MutationProjectionPending, appwire.MutationProjectionReflected, appwire.MutationProjectionRemoved:
		default:
			return fmt.Errorf("client mutation %q has invalid projection state %q", id, record.ProjectionState)
		}
	}
	for id, pending := range snapshot.PendingExecutions {
		if id == "" || pending.ClientMutationID != id {
			return fmt.Errorf("pending execution key %q does not match mutation ID %q", id, pending.ClientMutationID)
		}
	}
	seenDaemon := make(map[string]bool, len(snapshot.DaemonSteering))
	for _, entry := range snapshot.DaemonSteering {
		if entry.ID == "" || entry.TurnID == "" || strings.TrimSpace(entry.Text) == "" {
			return fmt.Errorf("daemon steering entry is incomplete: %+v", entry)
		}
		if seenDaemon[entry.ID] {
			return fmt.Errorf("daemon steering id %q is duplicated", entry.ID)
		}
		seenDaemon[entry.ID] = true
	}
	for _, outcome := range snapshot.RecoveryOutcomes {
		if outcome.TurnID == "" || outcome.Status == "" {
			return fmt.Errorf("recovery outcome is incomplete: %+v", outcome)
		}
	}
	return nil
}

func rejectTrailingClientMutationJSON(decoder *json.Decoder) error {
	var trailing any
	err := decoder.Decode(&trailing)
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err == nil {
		return errors.New("decode client mutation snapshot: trailing JSON value")
	}
	return fmt.Errorf("decode client mutation snapshot trailing data: %w", err)
}

// checkRetirementReady rereads this store's committed snapshot from its primary
// file with the production strict parser under the store serializer, so a
// concurrent mutation cannot interleave and a corrupt primary is surfaced
// rather than silently replaced by the in-memory generation. It never writes,
// repairs or closes the store.
func (s *clientMutationStore) checkRetirementReady() error {
	if s == nil || s.stateDir == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := loadClientMutationSnapshotFS(s.fs, s.stateDir, s.sessionID); err != nil {
		return err
	}
	return nil
}
