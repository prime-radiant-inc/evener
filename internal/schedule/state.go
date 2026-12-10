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
	"strings"
	"sync"
	"time"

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
	LastSlot      time.Time
	FailStreak    int
	PausedBy      string
	TargetSession string
	ActiveRun     *Run
	Runs          []Run
}

// Run records one scheduled or manual execution attempt.
type Run struct {
	RunID          string
	Slot           time.Time
	Manual         bool
	CollapsedCount int
	Status         string
	Reason         string
	SessionID      string
	InstanceID     string
	Ref            string
	TurnID         string
	Attempt        int
	MaxRun         time.Duration
	Grace          time.Duration
	StartedAt      time.Time
	EndedAt        time.Time
	Error          string
}
type jobStateJSON struct {
	LastSlot      string `json:"last_slot"`
	FailStreak    int    `json:"fail_streak"`
	PausedBy      string `json:"paused_by"`
	TargetSession string `json:"target_session"`
	ActiveRun     *Run   `json:"active_run"`
	Runs          []Run  `json:"runs"`
}
type runJSON struct {
	RunID          string `json:"run_id"`
	Slot           string `json:"slot"`
	Manual         bool   `json:"manual"`
	CollapsedCount int    `json:"collapsed_count"`
	Status         string `json:"status"`
	Reason         string `json:"reason"`
	SessionID      string `json:"session_id"`
	InstanceID     string `json:"instance_id"`
	Ref            string `json:"ref,omitempty"`
	TurnID         string `json:"turn_id"`
	Attempt        int    `json:"attempt"`
	MaxRun         string `json:"max_run,omitempty"`
	Grace          string `json:"grace,omitempty"`
	StartedAt      string `json:"started_at"`
	EndedAt        string `json:"ended_at"`
	Error          string `json:"error"`
}

// MarshalJSON emits RFC3339 UTC timestamps and always emits runs as an array.
func (j JobState) MarshalJSON() ([]byte, error) {
	runs := j.Runs
	if runs == nil {
		runs = []Run{}
	}
	return json.Marshal(jobStateJSON{FormatUTCTime(j.LastSlot), j.FailStreak, j.PausedBy, j.TargetSession, j.ActiveRun, runs})
}

func (j *JobState) UnmarshalJSON(data []byte) error { // normalizes timestamps to UTC
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("job state must be a JSON object")
	}
	var raw jobStateJSON
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return err
	}
	lastSlot, err := parseUTCTime(raw.LastSlot)
	if err != nil {
		return fmt.Errorf("last_slot: %w", err)
	}
	runs := raw.Runs
	if runs == nil {
		runs = []Run{}
	}
	if raw.ActiveRun != nil && raw.ActiveRun.Status == "claimed" {
		raw.ActiveRun.Status = StatusPending
	}
	*j = JobState{lastSlot, raw.FailStreak, raw.PausedBy, raw.TargetSession, raw.ActiveRun, runs}
	return nil
}

// MarshalJSON emits RFC3339 UTC timestamps and duration strings.
func (r Run) MarshalJSON() ([]byte, error) {
	var maxRun, grace string
	if r.MaxRun > 0 {
		maxRun = FormatDuration(r.MaxRun)
	}
	if r.Grace > 0 {
		grace = FormatDuration(r.Grace)
	}
	return json.Marshal(runJSON{
		r.RunID, FormatUTCTime(r.Slot), r.Manual, r.CollapsedCount, r.Status,
		r.Reason, r.SessionID, r.InstanceID, r.Ref, r.TurnID, r.Attempt,
		maxRun, grace, FormatUTCTime(r.StartedAt), FormatUTCTime(r.EndedAt), r.Error,
	})
}

// UnmarshalJSON decodes a Run object, normalizing timestamps to UTC.
func (r *Run) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("run must be a JSON object")
	}
	var raw runJSON
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return err
	}
	slot, err := parseUTCTime(raw.Slot)
	if err != nil {
		return fmt.Errorf("slot: %w", err)
	}
	startedAt, err := parseUTCTime(raw.StartedAt)
	if err != nil {
		return fmt.Errorf("started_at: %w", err)
	}
	endedAt, err := parseUTCTime(raw.EndedAt)
	if err != nil {
		return fmt.Errorf("ended_at: %w", err)
	}
	maxRun, err := parseOptionalStateDuration(raw.MaxRun, "max_run")
	if err != nil {
		return err
	}
	grace, err := parseOptionalStateDuration(raw.Grace, "grace")
	if err != nil {
		return err
	}
	*r = Run{
		raw.RunID, slot, raw.Manual, raw.CollapsedCount, raw.Status, raw.Reason,
		raw.SessionID, raw.InstanceID, raw.Ref, raw.TurnID, raw.Attempt,
		maxRun, grace, startedAt, endedAt, raw.Error,
	}
	return nil
}
func parseOptionalStateDuration(raw, field string) (time.Duration, error) {
	if strings.TrimSpace(raw) == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("%s: %w", field, err)
	}
	return d, nil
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
		return emptyState(), fmt.Errorf("%w: %w: top-level value must be a JSON object", ErrReadOnly, ErrCorruptState)
	}
	var env stateEnvelope
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return emptyState(), fmt.Errorf("%w: %w: %w", ErrReadOnly, ErrCorruptState, err)
	}
	if env.Version == nil {
		return emptyState(), fmt.Errorf("%w: %w: missing version", ErrReadOnly, ErrCorruptState)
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
			fmt.Errorf("%w: %w: got %d, want %d", ErrReadOnly, ErrUnsupportedVersion, *env.Version, StateVersion)
	}
	return State{Version: StateVersion, Jobs: env.Jobs}, nil
}
func emptyState() State {
	return State{Version: StateVersion, Jobs: make(map[string]*JobState)}
}

// Store persists state atomically and refuses to overwrite a corrupt file.
type Store struct {
	mu             sync.Mutex
	path           string
	readOnlyReason error
	keepRuns       map[string]int
}

func NewStore(path string) *Store { // creates a Store bound to path
	return &Store{path: path, keepRuns: make(map[string]int)}
}

func (s *Store) Load() (State, error) { // latches any read-only reason
	s.mu.Lock()
	defer s.mu.Unlock()
	state, reason := LoadState(s.path)
	s.readOnlyReason = reason
	return state, reason
}

func (s *Store) SetKeepRuns(jobID string, keep int) { // below 1 restores the default cap
	s.mu.Lock()
	defer s.mu.Unlock()
	if keep < 1 {
		delete(s.keepRuns, jobID)
		return
	}
	s.keepRuns[jobID] = keep
}

// Save writes state atomically, trimming terminal runs to each job's bound.
func (s *Store) Save(state State) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.readOnlyReason != nil {
		return s.readOnlyReason
	}
	if _, reason := LoadState(s.path); reason != nil {
		s.readOnlyReason = reason
		return reason
	}
	if state.Version != 0 && state.Version != StateVersion {
		return fmt.Errorf("%w: %w: got %d, want %d", ErrReadOnly, ErrUnsupportedVersion, state.Version, StateVersion)
	}
	wire := State{Version: StateVersion, Jobs: make(map[string]*JobState, len(state.Jobs))}
	for id, job := range state.Jobs {
		if job == nil {
			continue
		}
		cp := *job
		cp.Runs = append([]Run(nil), job.Runs...)
		if keep, ok := s.keepRuns[id]; ok && len(cp.Runs) > keep {
			cp.Runs = cp.Runs[:keep]
		}
		job.Runs = cp.Runs
		if job.ActiveRun != nil {
			active := *job.ActiveRun
			cp.ActiveRun = &active
		}
		wire.Jobs[id] = &cp
	}
	encoded, err := json.MarshalIndent(wire, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal schedule state: %w", err)
	}
	encoded = append(encoded, '\n')
	if err := os.MkdirAll(filepath.Dir(s.path), stateDirMode); err != nil {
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
func parseUTCTime(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, err
	}
	return t.UTC(), nil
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
