package schedule

import (
	"bytes"
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/execsupport/fsatomic"
)

const (
	// StateVersion is the schema version understood by this binary.
	StateVersion  = 1
	stateFileMode = 0o600
	stateDirMode  = 0o700
	// Lowercase Crockford base32 omits i, l, o, and u.
	idAlphabet    = "0123456789abcdefghjkmnpqrstvwxyz"
	idRandomBytes = 15
)

var (
	ErrReadOnly           = errors.New("schedule state is read-only")
	ErrUnsupportedVersion = errors.New("unsupported schedule state version")
	ErrCorruptState       = errors.New("corrupt schedule state")
	idEncoding            = base32.NewEncoding(idAlphabet).WithPadding(base32.NoPadding)
)

type State struct { // top-level versioned schedule runtime state
	Version int                  `json:"version"`
	Jobs    map[string]*JobState `json:"jobs"`
}

// JobState is the persisted runtime state for one scheduled job.
type JobState struct {
	LastSlot      time.Time       `json:"last_slot,omitzero"`
	FailStreak    int             `json:"fail_streak,omitempty"`
	PausedBy      string          `json:"paused_by,omitempty"`
	TargetSession string          `json:"target_session,omitempty"`
	ActiveRun     *Run            `json:"active_run,omitempty"`
	Pending       *PendingAttempt `json:"pending,omitempty"`
	Runs          []Run           `json:"runs,omitempty"`
	Notices       []Notice        `json:"notices,omitempty"`
}

// PendingAttempt holds a waiting scheduled slot or a start whose outcome is
// not yet known. Manual starts can be reconciled but never retried by cron.
type PendingAttempt struct {
	RunID             string    `json:"run_id"`
	Slot              time.Time `json:"slot,omitzero"`
	Manual            bool      `json:"manual,omitempty"`
	Reason            string    `json:"reason,omitempty"`
	StartedAt         time.Time `json:"started_at,omitzero"`
	InterruptedTurnID string    `json:"interrupted_turn_id,omitempty"`
	Ref               string    `json:"ref,omitempty"`
	SessionID         string    `json:"session_id,omitempty"`
	InstanceID        string    `json:"instance_id,omitempty"`
	StartMutationID   string    `json:"start_mutation_id,omitempty"`
	StickyRevision    string    `json:"sticky_revision,omitempty"`
	Error             string    `json:"error,omitempty"`
	// The attempt keeps its restriction across definition edits. CWD identifies a launch without a ref.
	Project *appwire.SessionCallerScope `json:"project,omitempty"`
	CWD     string                      `json:"cwd,omitempty"`
}

// Notice records one always-on outcome notification for a scheduled fire.
// Notices are bounded like Runs and shown through the existing Schedules
// outcome surface; they are not roster attention.
type Notice struct {
	Kind   string    `json:"kind"`
	Slot   time.Time `json:"slot,omitzero"`
	At     time.Time `json:"at,omitzero"`
	Reason string    `json:"reason,omitempty"`
	RunID  string    `json:"run_id,omitempty"`
	Ref    string    `json:"ref,omitempty"`
	TurnID string    `json:"turn_id,omitempty"`
	Error  string    `json:"error,omitempty"`
	// Notices can outlive their corresponding run in bounded history.
	Project *appwire.SessionCallerScope `json:"project,omitempty"`
	CWD     string                      `json:"cwd,omitempty"`
}

// Run records one scheduled or manual execution attempt.
type Run struct {
	RunID      string    `json:"run_id"`
	Slot       time.Time `json:"slot,omitzero"`
	Manual     bool      `json:"manual,omitempty"`
	Status     string    `json:"status"`
	Reason     string    `json:"reason,omitempty"`
	SessionID  string    `json:"session_id,omitempty"`
	InstanceID string    `json:"instance_id,omitempty"`
	Ref        string    `json:"ref,omitempty"`
	TurnID     string    `json:"turn_id,omitempty"`
	StartedAt  time.Time `json:"started_at,omitzero"`
	EndedAt    time.Time `json:"ended_at,omitzero"`
	Error      string    `json:"error,omitempty"`
	// A manual run can be restricted even on an unrestricted definition.
	Project *appwire.SessionCallerScope `json:"project,omitempty"`
	CWD     string                      `json:"cwd,omitempty"`
}

type stateEnvelope struct {
	Version *int                 `json:"version"`
	Jobs    map[string]*JobState `json:"jobs"`
}

// LoadState reads state.json. A missing file is an empty version-1 State. An
// unreadable, corrupt, or unsupported file yields a read-only State plus ErrReadOnly.
func LoadState(path string) (State, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return emptyState(), nil
		}
		return emptyState(), fmt.Errorf("%w: read %s: %w", ErrReadOnly, path, err)
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return emptyState(), fmt.Errorf("%w: %w (%s): top-level value must be a JSON object", ErrReadOnly, ErrCorruptState, path)
	}
	var env stateEnvelope
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return emptyState(), fmt.Errorf("%w: %w (%s): %w", ErrReadOnly, ErrCorruptState, path, err)
	}
	if env.Version == nil {
		return emptyState(), fmt.Errorf("%w: %w (%s): missing version", ErrReadOnly, ErrCorruptState, path)
	}
	if env.Jobs == nil {
		env.Jobs = make(map[string]*JobState)
	}
	for id, js := range env.Jobs {
		if js == nil {
			delete(env.Jobs, id)
		}
	}
	if *env.Version != StateVersion {
		return State{Version: *env.Version, Jobs: env.Jobs},
			fmt.Errorf("%w: %w (%s): got %d, want %d", ErrReadOnly, ErrUnsupportedVersion, path, *env.Version, StateVersion)
	}
	return State{Version: StateVersion, Jobs: env.Jobs}, nil
}

func emptyState() State {
	return State{Version: StateVersion, Jobs: make(map[string]*JobState)}
}

// Store persists state atomically and refuses to overwrite a corrupt file after
// Load has latched a read-only reason.
type Store struct {
	mu             sync.Mutex
	path           string
	readOnlyReason error
}

func NewStore(path string) *Store { // creates a Store bound to path
	return &Store{path: path}
}

func (s *Store) Load() (State, error) { // latches any read-only reason
	s.mu.Lock()
	defer s.mu.Unlock()
	state, reason := LoadState(s.path)
	s.readOnlyReason = reason
	return state, reason
}

// Save writes state atomically. Callers Load first, so a corrupt file is
// already latched read-only and cannot be overwritten.
func (s *Store) Save(state State) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.readOnlyReason != nil {
		return s.readOnlyReason
	}
	if state.Version != 0 && state.Version != StateVersion {
		return fmt.Errorf("%w: %w: got %d, want %d", ErrReadOnly, ErrUnsupportedVersion, state.Version, StateVersion)
	}
	state.Version = StateVersion
	if state.Jobs == nil {
		state.Jobs = make(map[string]*JobState)
	}
	encoded, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal schedule state: %w", err)
	}
	encoded = append(encoded, '\n')
	if err := fsatomic.MkdirAll(filepath.Dir(s.path), stateDirMode); err != nil {
		return fmt.Errorf("create schedule state dir: %w", err)
	}
	if err := fsatomic.Write(s.path, encoded, stateFileMode); err != nil && !errors.Is(err, fsatomic.ErrPublished) {
		return fmt.Errorf("write schedule state: %w", err)
	}
	return nil
}

func FormatUTCTime(t time.Time) string { // RFC3339 UTC, "" for the zero time
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b.UTC()
	}
	return a.UTC()
}

func NewRunID() string { return newBase32ID("run_") } // mints a run_ identifier
func NewJobID() string { return newBase32ID("sch_") } // mints a sch_ identifier
func newBase32ID(prefix string) string {
	var buf [idRandomBytes]byte
	if _, err := io.ReadFull(rand.Reader, buf[:]); err != nil {
		panic(fmt.Sprintf("schedule: crypto/rand failed: %v", err))
	}
	return prefix + idEncoding.EncodeToString(buf[:])
}
