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
	// StateVersion is the schema version of schedules/state.json understood by
	// this binary.
	StateVersion = 1

	stateFileMode = 0o600
	stateDirMode  = 0o700

	// Lowercase Crockford base32 alphabet: unambiguous (omits i, l, o, u) and
	// valid inside the schedule job-id grammar.
	idAlphabet = "0123456789abcdefghjkmnpqrstvwxyz"
	// 15 bytes = 120 bits of entropy (>= 100 bits) and exactly 24 base32 chars
	// with no trailing padding bits.
	idRandomBytes = 15
)

var (
	// ErrReadOnly reports that the state store cannot be written because the
	// on-disk file is unreadable, corrupt, or from an unsupported version.
	ErrReadOnly = errors.New("schedule state is read-only")

	// ErrUnsupportedVersion reports that state.json carries a schema version
	// other than StateVersion.
	ErrUnsupportedVersion = errors.New("unsupported schedule state version")

	// ErrCorruptState reports that state.json could not be decoded as valid
	// schedule runtime state.
	ErrCorruptState = errors.New("corrupt schedule state")

	idEncoding = base32.NewEncoding(idAlphabet).WithPadding(base32.NoPadding)
)

// State is the top-level versioned schedule runtime state stored in
// schedules/state.json.
type State struct {
	Version int                  `json:"version"`
	Jobs    map[string]*JobState `json:"jobs"`
}

// JobState holds the persisted runtime state for a single scheduled job.
type JobState struct {
	LastSlot       time.Time
	FailStreak     int
	PausedBy       string
	PausedFileHash string
	RepairSentAt   time.Time
	RepairsTotal   int
	RepairError    string
	TargetSession  string
	ActiveRun      *Run
	Runs           []Run
}

// Run records one scheduled or manual execution attempt for a job.
type Run struct {
	RunID           string
	Slot            time.Time
	Manual          bool
	CollapsedCount  int
	Status          string
	Reason          string
	SessionID       string
	InstanceID      string
	Ref             string
	TurnID          string
	Attempt         int
	StartUncertain  bool
	TargetRecreated bool
	MaxRun          time.Duration
	Grace           time.Duration
	StartedAt       time.Time
	EndedAt         time.Time
	Error           string
}

type jobStateJSON struct {
	LastSlot       string `json:"last_slot"`
	FailStreak     int    `json:"fail_streak"`
	PausedBy       string `json:"paused_by"`
	PausedFileHash string `json:"paused_file_hash"`
	RepairSentAt   string `json:"repair_sent_at"`
	RepairsTotal   int    `json:"repairs_total"`
	RepairError    string `json:"repair_error"`
	TargetSession  string `json:"target_session"`
	ActiveRun      *Run   `json:"active_run"`
	Runs           []Run  `json:"runs"`
}

type runJSON struct {
	RunID           string `json:"run_id"`
	Slot            string `json:"slot"`
	Manual          bool   `json:"manual"`
	CollapsedCount  int    `json:"collapsed_count"`
	Status          string `json:"status"`
	Reason          string `json:"reason"`
	SessionID       string `json:"session_id"`
	InstanceID      string `json:"instance_id"`
	Ref             string `json:"ref,omitempty"`
	TurnID          string `json:"turn_id"`
	Attempt         int    `json:"attempt"`
	StartUncertain  bool   `json:"start_uncertain,omitempty"`
	TargetRecreated bool   `json:"target_recreated"`
	MaxRun          string `json:"max_run,omitempty"`
	Grace           string `json:"grace,omitempty"`
	StartedAt       string `json:"started_at"`
	EndedAt         string `json:"ended_at"`
	Error           string `json:"error"`
}

// MarshalJSON encodes JobState using the exact field names and RFC3339 UTC
// string timestamps defined for state.json.
func (j JobState) MarshalJSON() ([]byte, error) {
	runs := j.Runs
	if runs == nil {
		runs = []Run{}
	}
	return json.Marshal(jobStateJSON{
		LastSlot:       FormatUTCTime(j.LastSlot),
		FailStreak:     j.FailStreak,
		PausedBy:       j.PausedBy,
		PausedFileHash: j.PausedFileHash,
		RepairSentAt:   FormatUTCTime(j.RepairSentAt),
		RepairsTotal:   j.RepairsTotal,
		RepairError:    j.RepairError,
		TargetSession:  j.TargetSession,
		ActiveRun:      j.ActiveRun,
		Runs:           runs,
	})
}

// UnmarshalJSON decodes a JobState object, normalizing timestamps to UTC and
// rejecting null entries.
func (j *JobState) UnmarshalJSON(data []byte) error {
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
	repairSentAt, err := parseUTCTime(raw.RepairSentAt)
	if err != nil {
		return fmt.Errorf("repair_sent_at: %w", err)
	}
	runs := raw.Runs
	if runs == nil {
		runs = []Run{}
	}
	*j = JobState{
		LastSlot:       lastSlot,
		FailStreak:     raw.FailStreak,
		PausedBy:       raw.PausedBy,
		PausedFileHash: raw.PausedFileHash,
		RepairSentAt:   repairSentAt,
		RepairsTotal:   raw.RepairsTotal,
		RepairError:    raw.RepairError,
		TargetSession:  raw.TargetSession,
		ActiveRun:      raw.ActiveRun,
		Runs:           runs,
	}
	return nil
}

// MarshalJSON encodes Run using the exact field names and RFC3339 UTC string
// timestamps defined for state.json.
func (r Run) MarshalJSON() ([]byte, error) {
	var maxRunStr, graceStr string
	if r.MaxRun > 0 {
		maxRunStr = FormatDuration(r.MaxRun)
	}
	if r.Grace > 0 {
		graceStr = FormatDuration(r.Grace)
	}
	return json.Marshal(runJSON{
		RunID:           r.RunID,
		Slot:            FormatUTCTime(r.Slot),
		Manual:          r.Manual,
		CollapsedCount:  r.CollapsedCount,
		Status:          r.Status,
		Reason:          r.Reason,
		SessionID:       r.SessionID,
		InstanceID:      r.InstanceID,
		Ref:             r.Ref,
		TurnID:          r.TurnID,
		Attempt:         r.Attempt,
		StartUncertain:  r.StartUncertain,
		TargetRecreated: r.TargetRecreated,
		MaxRun:          maxRunStr,
		Grace:           graceStr,
		StartedAt:       FormatUTCTime(r.StartedAt),
		EndedAt:         FormatUTCTime(r.EndedAt),
		Error:           r.Error,
	})
}

// UnmarshalJSON decodes a Run object, normalizing timestamps to UTC and
// rejecting null entries.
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
	var maxRun, grace time.Duration
	if strings.TrimSpace(raw.MaxRun) != "" {
		d, parseErr := time.ParseDuration(strings.TrimSpace(raw.MaxRun))
		if parseErr != nil {
			return fmt.Errorf("max_run: %w", parseErr)
		}
		maxRun = d
	}
	if strings.TrimSpace(raw.Grace) != "" {
		d, parseErr := time.ParseDuration(strings.TrimSpace(raw.Grace))
		if parseErr != nil {
			return fmt.Errorf("grace: %w", parseErr)
		}
		grace = d
	}
	*r = Run{
		RunID:           raw.RunID,
		Slot:            slot,
		Manual:          raw.Manual,
		CollapsedCount:  raw.CollapsedCount,
		Status:          raw.Status,
		Reason:          raw.Reason,
		SessionID:       raw.SessionID,
		InstanceID:      raw.InstanceID,
		Ref:             raw.Ref,
		TurnID:          raw.TurnID,
		Attempt:         raw.Attempt,
		StartUncertain:  raw.StartUncertain,
		TargetRecreated: raw.TargetRecreated,
		MaxRun:          maxRun,
		Grace:           grace,
		StartedAt:       startedAt,
		EndedAt:         endedAt,
		Error:           raw.Error,
	}
	return nil
}

type stateEnvelope struct {
	Version *int            `json:"version"`
	Jobs    json.RawMessage `json:"jobs"`
}

// LoadState reads and decodes state.json at path. A missing file yields a fresh
// empty version-1 State with a nil reason. An unreadable file, corrupt JSON, or
// unsupported version returns a usable read-only State alongside a non-nil
// readOnlyReason wrapping ErrReadOnly.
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
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	if err := dec.Decode(&env); err != nil {
		return emptyState(), fmt.Errorf("%w: %w: %w", ErrReadOnly, ErrCorruptState, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return emptyState(), fmt.Errorf("%w: %w: trailing JSON data", ErrReadOnly, ErrCorruptState)
		}
		return emptyState(), fmt.Errorf("%w: %w: %w", ErrReadOnly, ErrCorruptState, err)
	}
	if env.Version == nil {
		return emptyState(), fmt.Errorf("%w: %w: missing version", ErrReadOnly, ErrCorruptState)
	}

	if *env.Version != StateVersion {
		// Best-effort job decode for read-only inspection; an incompatible
		// future schema still reports ErrUnsupportedVersion with an empty map.
		jobs, _ := decodeJobsMap(env.Jobs)
		if jobs == nil {
			jobs = make(map[string]*JobState)
		}
		return State{
			Version: *env.Version,
			Jobs:    jobs,
		}, fmt.Errorf("%w: %w: got %d, want %d", ErrReadOnly, ErrUnsupportedVersion, *env.Version, StateVersion)
	}

	jobs, err := decodeJobsMap(env.Jobs)
	if err != nil {
		return emptyState(), fmt.Errorf("%w: %w: %w", ErrReadOnly, ErrCorruptState, err)
	}
	return State{
		Version: StateVersion,
		Jobs:    jobs,
	}, nil
}

func decodeJobsMap(raw json.RawMessage) (map[string]*JobState, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return make(map[string]*JobState), nil
	}
	if trimmed[0] != '{' {
		return nil, errors.New("jobs must be a JSON object")
	}
	var rawJobs map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &rawJobs); err != nil {
		return nil, err
	}
	jobs := make(map[string]*JobState, len(rawJobs))
	for id, entry := range rawJobs {
		var js JobState
		if err := json.Unmarshal(entry, &js); err != nil {
			return nil, fmt.Errorf("job %q: %w", id, err)
		}
		jobs[id] = &js
	}
	return jobs, nil
}

func emptyState() State {
	return State{
		Version: StateVersion,
		Jobs:    make(map[string]*JobState),
	}
}

// Store persists versioned schedule runtime state atomically to one state.json
// path, enforcing read-only protection against unsupported or corrupt files and
// per-job keep_runs trimming on Save.
type Store struct {
	mu             sync.Mutex
	path           string
	checked        bool
	readOnlyReason error
	keepRuns       map[string]int
}

// NewStore creates a Store bound to path.
func NewStore(path string) *Store {
	return &Store{
		path:     path,
		keepRuns: make(map[string]int),
	}
}

// Load reads state from disk and latches any read-only reason on the Store.
func (s *Store) Load() (State, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	state, reason := LoadState(s.path)
	s.checked = true
	s.readOnlyReason = reason
	return state, reason
}

// ReadOnlyReason returns the read-only error latched by Load or Save, or nil
// when the store is writable.
func (s *Store) ReadOnlyReason() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readOnlyReason
}

// SetKeepRuns configures the terminal run-record retention cap for jobID. A
// value less than 1 resets jobID to the default cap (20).
func (s *Store) SetKeepRuns(jobID string, keep int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if keep < 1 {
		delete(s.keepRuns, jobID)
		return
	}
	s.keepRuns[jobID] = keep
}

// Save atomically writes state to disk with mode 0600, trimming each job's
// terminal runs slice to its keep_runs bound while never trimming active_run.
// It refuses to overwrite a file whose version is unsupported or whose JSON is
// corrupt, and treats fsatomic.ErrPublished as success because the rename has
// already landed.
func (s *Store) Save(state State) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.readOnlyReason != nil {
		return s.readOnlyReason
	}
	if !s.checked {
		_, reason := LoadState(s.path)
		s.checked = true
		if reason != nil {
			s.readOnlyReason = reason
			return reason
		}
	}
	if state.Version != 0 && state.Version != StateVersion {
		return fmt.Errorf("%w: %w: got %d, want %d", ErrReadOnly, ErrUnsupportedVersion, state.Version, StateVersion)
	}

	wire := State{
		Version: StateVersion,
		Jobs:    make(map[string]*JobState, len(state.Jobs)),
	}
	for id, job := range state.Jobs {
		if job == nil {
			continue
		}
		var runs []Run
		if keep, ok := s.keepRunsForLocked(id); ok {
			runs = trimRuns(job.Runs, keep)
		} else {
			runs = cloneRuns(job.Runs)
		}
		cp := *job
		cp.Runs = runs
		if job.ActiveRun != nil {
			activeCopy := *job.ActiveRun
			cp.ActiveRun = &activeCopy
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

	for id, job := range state.Jobs {
		if job == nil {
			continue
		}
		job.Runs = wire.Jobs[id].Runs
	}
	return nil
}

func (s *Store) keepRunsForLocked(jobID string) (int, bool) {
	if keep, ok := s.keepRuns[jobID]; ok && keep >= 1 {
		return keep, true
	}
	return 0, false
}

func cloneRuns(runs []Run) []Run {
	if runs == nil {
		return []Run{}
	}
	out := make([]Run, len(runs))
	copy(out, runs)
	return out
}

func trimRuns(runs []Run, keep int) []Run {
	if len(runs) <= keep {
		if runs == nil {
			return []Run{}
		}
		out := make([]Run, len(runs))
		copy(out, runs)
		return out
	}
	out := make([]Run, keep)
	copy(out, runs[:keep])
	return out
}

func FormatUTCTime(t time.Time) string {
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

// NewRunID mints a unique run identifier prefixed with "run_" followed by
// lowercase unambiguous base32 with 120 bits of cryptographic entropy.
func NewRunID() string {
	return newBase32ID("run_")
}

// NewJobID mints a unique job identifier prefixed with "sch_" followed by
// lowercase unambiguous base32 with 120 bits of cryptographic entropy.
func NewJobID() string {
	return newBase32ID("sch_")
}

func newBase32ID(prefix string) string {
	var buf [idRandomBytes]byte
	if _, err := io.ReadFull(rand.Reader, buf[:]); err != nil {
		panic(fmt.Sprintf("schedule: crypto/rand failed: %v", err))
	}
	return prefix + idEncoding.EncodeToString(buf[:])
}
