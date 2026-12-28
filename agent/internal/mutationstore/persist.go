package mutationstore

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/spf13/afero"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/execsupport/fsatomic"
)

const (
	persistSubdir   = "mutations"
	snapshotVersion = 1
)

type writeKind uint8

const (
	writeReservation writeKind = iota
	writeEffect
)

// FilePath is the primary snapshot file for one session's durable client
// mutations.
func FilePath(stateDir, sessionID string) string {
	return filepath.Join(stateDir, persistSubdir, sessionID+".json")
}

// Load reads and strictly validates a session's durable client mutation
// snapshot, normalizing legacy stored values and settling reservations a dead
// process left. A missing file is an empty snapshot.
func Load(fs afero.Fs, stateDir, sessionID string) (Snapshot, error) {
	empty := NewEmptySnapshot(sessionID)
	if stateDir == "" {
		return empty, nil
	}
	data, err := afero.ReadFile(fs, FilePath(stateDir, sessionID))
	if os.IsNotExist(err) {
		return empty, nil
	}
	if err != nil {
		return Snapshot{}, fmt.Errorf("read client mutation snapshot: %w", err)
	}
	snapshot, err := Decode(data, sessionID)
	if err != nil {
		return Snapshot{}, err
	}
	// A note written before the write-path control strip can still carry
	// terminal controls. Normalizing at load covers every reader of the
	// authority at once (the session's store, the published committed cut, and
	// ReadCanonicalHumanNote), and the next commit persists the cleaned value.
	if snapshot.HumanNote != nil {
		cleaned := StripTextControls(*snapshot.HumanNote)
		snapshot.HumanNote = &cleaned
	}
	forgetRunningTurnNoOneOwns(&snapshot)
	if err := settleDeadReservations(&snapshot, sessionID, nil); err != nil {
		return Snapshot{}, err
	}
	return snapshot, nil
}

// Decode strictly decodes and validates one stored snapshot without normalizing
// it or settling reservations.
func Decode(data []byte, sessionID string) (Snapshot, error) {
	var snapshot Snapshot
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&snapshot); err != nil {
		return Snapshot{}, fmt.Errorf("decode client mutation snapshot: %w", err)
	}
	if err := rejectTrailingClientMutationJSON(decoder); err != nil {
		return Snapshot{}, err
	}
	if err := validateClientMutationSnapshot(snapshot, sessionID); err != nil {
		return Snapshot{}, fmt.Errorf("validate client mutation snapshot: %w", err)
	}
	// Clear legacy settlement timestamps after strict decode so subsequent
	// writes omit settled_at instead of echoing it back through omitzero.
	for id, record := range snapshot.Journal {
		if !record.SettledAt.IsZero() {
			record.SettledAt = time.Time{}
			snapshot.Journal[id] = record
		}
	}
	return snapshot, nil
}

// NewEmptySnapshot returns a valid empty snapshot for sessionID.
func NewEmptySnapshot(sessionID string) Snapshot {
	return Snapshot{
		Version:            snapshotVersion,
		SessionID:          sessionID,
		Journal:            make(map[string]Record),
		BudgetReservations: make(map[string]BudgetReservation),
		PendingExecutions:  make(PendingExecutions),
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

func (rejection Rejection) MarshalJSON() ([]byte, error) {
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

func (rejection *Rejection) UnmarshalJSON(data []byte) error {
	var stored clientMutationRejectionJSON
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&stored); err != nil {
		return err
	}
	if err := rejectTrailingClientMutationJSON(decoder); err != nil {
		return err
	}
	*rejection = Rejection{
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

func (pending PendingExecutions) MarshalJSON() ([]byte, error) {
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

func (pending *PendingExecutions) UnmarshalJSON(data []byte) error {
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
	decoded := make(PendingExecutions, len(encoded))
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

func validateClientMutationSnapshot(snapshot Snapshot, sessionID string) error {
	if snapshot.Version != snapshotVersion {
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
			if record.OperationState == OperationInFlight {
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
		case OperationInFlight, OperationApplied, OperationTerminal:
			if record.Rejection != nil {
				return fmt.Errorf("client mutation %q has rejection outside rejected state", id)
			}
		case OperationRejected:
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

// save writes next in place of the saved snapshot and reports whether it did.
func (s *Store) save(next Snapshot, kind writeKind) (published bool, err error) {
	published, err = saveClientMutationSnapshotFS(s.fs, s.stateDir, s.sessionID, next, kind, s.Faults)
	if published && !s.dirNamed && s.stateDir != "" {
		s.dirNamed = fsatomic.SyncDirFS(s.fs, s.stateDir) == nil
	}
	return published, err
}

func saveClientMutationSnapshotFS(
	fs afero.Fs,
	stateDir string,
	sessionID string,
	snapshot Snapshot,
	kind writeKind,
	faults Faults,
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

	path := FilePath(stateDir, sessionID)
	dir := filepath.Dir(path)
	// The store confirms the name of dir (see save), not of those above it.
	if err := fsatomic.MkdirAllFS(fs, stateDir, 0o755); err != nil {
		return false, fmt.Errorf("create state dir: %w", err)
	}
	if err := fs.MkdirAll(dir, 0o755); err != nil {
		return false, fmt.Errorf("create client mutations dir: %w", err)
	}
	if kind == writeEffect && faults.BeforeEffectSnapshotRename != nil {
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
	if kind == writeEffect && faults.AfterEffectSnapshotRename != nil {
		if err := faults.AfterEffectSnapshotRename(); err != nil {
			return true, err
		}
	}
	return true, nil
}

// StripTextControls removes every control character except the newline that
// gives paragraph structure from text bound for a terminal or a display
// surface. Stored human note authority is normalized with the same rule at
// load, so a journal written before the write-path strip reads back clean.
func StripTextControls(text string) string {
	if !strings.ContainsFunc(text, isTextControl) {
		return text
	}
	var stripped strings.Builder
	stripped.Grow(len(text))
	for _, r := range text {
		switch {
		case r == '\n':
			stripped.WriteRune(r)
		case r == '\r':
			// Dropped rather than spaced: a CRLF pair must not leave a trailing
			// space behind on the line.
		case unicode.IsControl(r) && unicode.IsSpace(r):
			// A whitespace control (tab, NEL (U+0085), vertical tab) keeps words
			// apart as a space instead of gluing them together.
			stripped.WriteByte(' ')
		case unicode.IsControl(r):
			// Every other control goes.
		default:
			stripped.WriteRune(r)
		}
	}
	return stripped.String()
}

// isTextControl reports whether r is a control character that must not survive
// into re-served text: every control except the newline.
func isTextControl(r rune) bool {
	return unicode.IsControl(r) && r != '\n'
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
func forgetRunningTurnNoOneOwns(snapshot *Snapshot) {
	if snapshot.ActiveTurnID == "" {
		return
	}
	for _, pending := range snapshot.PendingExecutions {
		if pending.TurnID == snapshot.ActiveTurnID &&
			(pending.Method == MethodQueue || pending.Method == MethodStart) {
			return
		}
	}
	snapshot.ActiveTurnID = ""
}
