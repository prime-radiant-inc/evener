package hubcore

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"

	"github.com/spf13/afero"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
)

const (
	deletionSnapshotVersion = 1
	deletionStateSubdir     = "deletions"
	deletionStateFilename   = "state.json"
)

// DeletionState is the host-authoritative lifecycle of a deleted target.
type DeletionState string

const (
	DeletionStateDeleting DeletionState = "deleting"
	DeletionStateDeleted  DeletionState = "deleted"
)

// DeletionTarget is the stable identity of one session governed by a project
// deletion. No target-directory path is retained as deletion authority.
// StateProjectID names the project whose state directory holds the session
// when that differs from the deleted project (a subagent that ran from another
// directory); it is a validated identifier, never a path, and empty means the
// deleted project's own directory.
type DeletionTarget struct {
	Ref            string `json:"ref"`
	ThreadID       string `json:"thread_id"`
	StateProjectID string `json:"state_project_id,omitempty"`
}

// DeletionRecord is one irrevocable deletion generation. SessionOnly marks a
// generation begun by individual session deletion: it fences the same stable
// target as a project generation, but it is never resumed by (or merged into)
// a project deletion, and DeletingProject ignores it. RootThreadID names the
// session whose delete discovered a SessionOnly tree's targets; it is empty
// for a single-session record and for every project generation.
type DeletionRecord struct {
	ProjectID    string           `json:"project_id"`
	Generation   uint64           `json:"generation"`
	State        DeletionState    `json:"state"`
	WholeProject bool             `json:"whole_project"`
	SessionOnly  bool             `json:"session_only,omitempty"`
	RootThreadID string           `json:"root_thread_id,omitempty"`
	Targets      []DeletionTarget `json:"targets"`
}

type deletionSnapshot struct {
	Version uint64           `json:"version"`
	Records []DeletionRecord `json:"records"`
}

type deletionStoreFaults struct {
	BeforeRename func() error
	AfterRename  func() error
}

// DeletionStore persists host deletion fences outside project/session state.
type DeletionStore struct {
	mu     sync.Mutex
	fs     afero.Fs
	root   string
	state  deletionSnapshot
	faults deletionStoreFaults
}

// NewDeletionStore opens the host deletion store under stateRoot.
func NewDeletionStore(stateRoot string) (*DeletionStore, error) {
	return newDeletionStoreFS(afero.NewOsFs(), stateRoot, deletionStoreFaults{})
}

func newDeletionStoreFS(fs afero.Fs, stateRoot string, faults deletionStoreFaults) (*DeletionStore, error) {
	state, err := loadDeletionSnapshotFS(fs, stateRoot)
	if err != nil {
		return nil, err
	}
	return &DeletionStore{fs: fs, root: stateRoot, state: state, faults: faults}, nil
}

// Begin durably fences every target in a new project deletion generation.
// An existing incomplete generation is returned unchanged for retry.
func (s *DeletionStore) Begin(projectID string, targets []DeletionTarget) (DeletionRecord, error) {
	return s.BeginProject(projectID, targets, true)
}

// BeginProject durably fences targets and records whether they still
// constitute the complete project deletion set.
func (s *DeletionStore) BeginProject(projectID string, targets []DeletionTarget, wholeProject bool) (DeletionRecord, error) {
	return s.begin(projectID, targets, false, wholeProject, "", func(record DeletionRecord, _ []DeletionTarget) bool {
		return !record.SessionOnly && record.State == DeletionStateDeleting
	})
}

// BeginSession durably fences one individual session deletion under the
// project that owns its state. A session record reuses only its own
// incomplete generation for the same target. It never merges with a project
// generation, whose target set governs a different deletion, and it never
// becomes the generation DeletingProject resumes.
func (s *DeletionStore) BeginSession(projectID string, target DeletionTarget) (DeletionRecord, error) {
	return s.begin(projectID, []DeletionTarget{target}, true, false, "", func(record DeletionRecord, normalized []DeletionTarget) bool {
		return record.SessionOnly && record.State == DeletionStateDeleting &&
			len(record.Targets) == 1 && record.Targets[0] == normalized[0]
	})
}

// BeginSessionTree durably fences one session's whole owned subtree. The root
// names the session whose delete discovered the targets, so a retry of that
// root reuses the in-progress generation even after the root's own metadata is
// gone and the targets can no longer be rediscovered from the index.
func (s *DeletionStore) BeginSessionTree(projectID, rootThreadID string, targets []DeletionTarget) (DeletionRecord, error) {
	if err := identifier.ValidateSessionID(rootThreadID); err != nil {
		return DeletionRecord{}, fmt.Errorf("invalid deletion root thread ID: %w", err)
	}
	return s.begin(projectID, targets, true, false, rootThreadID, func(record DeletionRecord, _ []DeletionTarget) bool {
		return record.SessionOnly && record.State == DeletionStateDeleting && record.RootThreadID == rootThreadID
	})
}

// begin is the one generation-creation path both scopes share: validate,
// normalize, reuse an incomplete generation the scope's predicate accepts, or
// append the next generation for the project.
func (s *DeletionStore) begin(
	projectID string,
	targets []DeletionTarget,
	sessionOnly, wholeProject bool,
	rootThreadID string,
	reuse func(record DeletionRecord, normalized []DeletionTarget) bool,
) (DeletionRecord, error) {
	if s == nil {
		return DeletionRecord{}, errors.New("deletion store is not configured")
	}
	if err := identifier.ValidateProjectID(projectID); err != nil {
		return DeletionRecord{}, fmt.Errorf("invalid deletion project ID: %w", err)
	}
	normalized, err := normalizeDeletionTargets(targets)
	if err != nil {
		return DeletionRecord{}, err
	}
	if len(normalized) == 0 {
		return DeletionRecord{}, errors.New("deletion target set is empty")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	var generation uint64
	for _, record := range s.state.Records {
		if record.ProjectID != projectID {
			continue
		}
		if record.Generation > generation {
			generation = record.Generation
		}
		if reuse(record, normalized) {
			return cloneDeletionRecord(record), nil
		}
	}
	record := DeletionRecord{
		ProjectID:    projectID,
		Generation:   generation + 1,
		State:        DeletionStateDeleting,
		WholeProject: wholeProject,
		SessionOnly:  sessionOnly,
		RootThreadID: rootThreadID,
		Targets:      normalized,
	}
	next := cloneDeletionSnapshot(s.state)
	next.Records = append(next.Records, record)
	if err := s.commitLocked(next); err != nil {
		return DeletionRecord{}, err
	}
	return cloneDeletionRecord(record), nil
}

// MarkDeleted advances one generation only after its governed cleanup is done.
func (s *DeletionStore) MarkDeleted(projectID string, generation uint64) error {
	if s == nil {
		return errors.New("deletion store is not configured")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := cloneDeletionSnapshot(s.state)
	for i := range next.Records {
		record := &next.Records[i]
		if record.ProjectID != projectID || record.Generation != generation {
			continue
		}
		if record.State == DeletionStateDeleted {
			return nil
		}
		record.State = DeletionStateDeleted
		return s.commitLocked(next)
	}
	return fmt.Errorf("deletion generation %s/%d not found", projectID, generation)
}

// Abandon removes one in-progress generation whose governed cleanup was
// refused before the target was removed. The fence existed only across that
// destructive window: leaving it behind would turn an intact, resumable
// session into a terminal deletion for every later read. A deleted generation
// is irrevocable and cannot be abandoned.
func (s *DeletionStore) Abandon(projectID string, generation uint64) error {
	if s == nil {
		return errors.New("deletion store is not configured")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := cloneDeletionSnapshot(s.state)
	for i := range next.Records {
		record := next.Records[i]
		if record.ProjectID != projectID || record.Generation != generation {
			continue
		}
		if record.State == DeletionStateDeleted {
			return fmt.Errorf("deletion generation %s/%d is already deleted", projectID, generation)
		}
		next.Records = append(next.Records[:i], next.Records[i+1:]...)
		return s.commitLocked(next)
	}
	return fmt.Errorf("deletion generation %s/%d not found", projectID, generation)
}

// Deleting returns every incomplete generation for startup recovery.
func (s *DeletionStore) Deleting() []DeletionRecord {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var records []DeletionRecord
	for _, record := range s.state.Records {
		if record.State == DeletionStateDeleting {
			records = append(records, cloneDeletionRecord(record))
		}
	}
	return records
}

// DeletingProject returns the incomplete generation for projectID, if any.
func (s *DeletionStore) DeletingProject(projectID string) (DeletionRecord, bool) {
	if s == nil {
		return DeletionRecord{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, record := range slices.Backward(s.state.Records) {
		if record.ProjectID == projectID && !record.SessionOnly && record.State == DeletionStateDeleting {
			return cloneDeletionRecord(record), true
		}
	}
	return DeletionRecord{}, false
}

// DeletingSession returns the in-progress session-tree generation that governs
// threadID, whether threadID is the root that began it or one of its targets.
// A single-target session record is not a tree and is never returned.
func (s *DeletionStore) DeletingSession(threadID string) (DeletionRecord, bool) {
	if s == nil || threadID == "" {
		return DeletionRecord{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, record := range slices.Backward(s.state.Records) {
		if !record.SessionOnly || record.RootThreadID == "" || record.State != DeletionStateDeleting {
			continue
		}
		if record.RootThreadID == threadID {
			return cloneDeletionRecord(record), true
		}
		for _, target := range record.Targets {
			if target.ThreadID == threadID {
				return cloneDeletionRecord(record), true
			}
		}
	}
	return DeletionRecord{}, false
}

// TargetState returns the retained authoritative state for a stable target.
func (s *DeletionStore) TargetState(ref, threadID string) (DeletionState, bool) {
	if s == nil {
		return "", false
	}
	ref, _ = normalizeDeletionLookup(ref, threadID)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state.targetState(ref)
}

func (state deletionSnapshot) targetState(ref string) (DeletionState, bool) {
	for _, record := range slices.Backward(state.Records) {
		for _, target := range record.Targets {
			if target.Ref == ref {
				return record.State, true
			}
		}
	}
	return "", false
}

func (s *DeletionStore) commitLocked(next deletionSnapshot) error {
	renamed, err := saveDeletionSnapshotFS(s.fs, s.root, next, s.faults)
	if renamed {
		s.state = next
	}
	return err
}

func normalizeDeletionTargets(targets []DeletionTarget) ([]DeletionTarget, error) {
	unique := make(map[string]DeletionTarget, len(targets))
	for _, target := range targets {
		ref, threadID := normalizeDeletionLookup(target.Ref, target.ThreadID)
		if err := identifier.ValidateSessionID(threadID); err != nil {
			return nil, fmt.Errorf("invalid deletion thread ID: %w", err)
		}
		parsed, err := appwire.ParseRef(ref)
		if err != nil || parsed.SourceID != appwire.LocalSourceID || parsed.ThreadID != threadID {
			return nil, fmt.Errorf("invalid local deletion ref %q", ref)
		}
		if target.StateProjectID != "" {
			if err := identifier.ValidateProjectID(target.StateProjectID); err != nil {
				return nil, fmt.Errorf("invalid deletion state project ID: %w", err)
			}
		}
		unique[ref] = DeletionTarget{Ref: ref, ThreadID: threadID, StateProjectID: target.StateProjectID}
	}
	out := make([]DeletionTarget, 0, len(unique))
	for _, target := range unique {
		out = append(out, target)
	}
	slices.SortFunc(out, func(a, b DeletionTarget) int { return cmp.Compare(a.Ref, b.Ref) })
	return out, nil
}

func normalizeDeletionLookup(ref, threadID string) (string, string) {
	if parsed, err := appwire.ParseRef(ref); err == nil {
		if threadID == "" {
			threadID = parsed.ThreadID
		}
		ref = parsed.String()
	} else if threadID == "" && identifier.ValidateSessionID(ref) == nil {
		threadID = ref
	}
	if ref == "" && threadID != "" {
		ref = appwire.Ref{SourceID: appwire.LocalSourceID, ThreadID: threadID}.String()
	}
	return ref, threadID
}

func deletionStatePath(stateRoot string) string {
	return filepath.Join(stateRoot, deletionStateSubdir, deletionStateFilename)
}

func loadDeletionSnapshotFS(fs afero.Fs, stateRoot string) (deletionSnapshot, error) {
	empty := deletionSnapshot{Version: deletionSnapshotVersion}
	if stateRoot == "" {
		return empty, nil
	}
	data, ok, err := readStateFile(fs, deletionStatePath(stateRoot), "deletion")
	if err != nil {
		return deletionSnapshot{}, err
	}
	if !ok {
		return empty, nil
	}
	var state deletionSnapshot
	if err := decodeStateFileStrict(data, "deletion", &state); err != nil {
		return deletionSnapshot{}, err
	}
	if err := validateDeletionSnapshot(state); err != nil {
		return deletionSnapshot{}, fmt.Errorf("validate deletion state: %w", err)
	}
	return state, nil
}

func saveDeletionSnapshotFS(
	fs afero.Fs,
	stateRoot string,
	state deletionSnapshot,
	faults deletionStoreFaults,
) (renamed bool, err error) {
	if stateRoot == "" {
		return true, nil
	}
	if err := validateDeletionSnapshot(state); err != nil {
		return false, err
	}
	data, err := json.Marshal(state)
	if err != nil {
		return false, fmt.Errorf("marshal deletion state: %w", err)
	}
	return writeStateFileAtomic(fs, deletionStatePath(stateRoot), stateRoot, "deletion", data, faults.BeforeRename, faults.AfterRename)
}

func validateDeletionSnapshot(state deletionSnapshot) error {
	if state.Version != deletionSnapshotVersion {
		return fmt.Errorf("unsupported deletion state version %d", state.Version)
	}
	seen := make(map[string]struct{}, len(state.Records))
	for _, record := range state.Records {
		if err := identifier.ValidateProjectID(record.ProjectID); err != nil {
			return fmt.Errorf("invalid project ID %q: %w", record.ProjectID, err)
		}
		if record.Generation == 0 {
			return fmt.Errorf("deletion project %q has zero generation", record.ProjectID)
		}
		switch record.State {
		case DeletionStateDeleting, DeletionStateDeleted:
		default:
			return fmt.Errorf("deletion project %q has invalid state %q", record.ProjectID, record.State)
		}
		if len(record.Targets) == 0 {
			return fmt.Errorf("deletion project %q has no targets", record.ProjectID)
		}
		if record.SessionOnly && record.WholeProject {
			return fmt.Errorf("session deletion project %q must not be whole-project", record.ProjectID)
		}
		if record.SessionOnly && len(record.Targets) > 1 && record.RootThreadID == "" {
			return fmt.Errorf("multi-target session deletion project %q has no root thread", record.ProjectID)
		}
		if record.SessionOnly && record.RootThreadID != "" {
			if err := identifier.ValidateSessionID(record.RootThreadID); err != nil {
				return fmt.Errorf("invalid session deletion root thread %q: %w", record.RootThreadID, err)
			}
		}
		key := fmt.Sprintf("%s/%d", record.ProjectID, record.Generation)
		if _, ok := seen[key]; ok {
			return fmt.Errorf("duplicate deletion generation %s", key)
		}
		seen[key] = struct{}{}
		if _, err := normalizeDeletionTargets(record.Targets); err != nil {
			return err
		}
	}
	return nil
}

func cloneDeletionSnapshot(state deletionSnapshot) deletionSnapshot {
	out := state
	out.Records = make([]DeletionRecord, len(state.Records))
	for i, record := range state.Records {
		out.Records[i] = cloneDeletionRecord(record)
	}
	return out
}

func cloneDeletionRecord(record DeletionRecord) DeletionRecord {
	record.Targets = append([]DeletionTarget(nil), record.Targets...)
	return record
}
