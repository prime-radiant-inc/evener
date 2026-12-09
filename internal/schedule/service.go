package schedule

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BurntSushi/toml"

	"primeradiant.com/evener/execsupport/fsatomic"
)

const (
	// CreateOutcomeCreated reports that Service.Create created a new job.
	CreateOutcomeCreated = "created"
	// CreateOutcomeUpdated reports that Service.Create updated an existing job
	// matched by declaration_key.
	CreateOutcomeUpdated = "updated"

	nextOccurrencesCount = 3
)

var (
	// ErrNotFound reports that no schedule definition exists for the given id.
	ErrNotFound = errors.New("schedule job not found")

	// ErrValidation reports that a schedule input or job id failed validation.
	ErrValidation = errors.New("invalid schedule definition")

	// ErrDuplicateDeclarationKey reports that a declaration_key is already
	// claimed by another schedule job.
	ErrDuplicateDeclarationKey = errors.New("duplicate declaration_key")
)

// JobInput carries the full definition fields accepted by Service.Create and
// Service.Update. Optional fields use zero/nil values to select defaults.
type JobInput struct {
	Name           string
	DeclarationKey string
	Cron           string
	Timezone       string
	Session        string
	Model          string
	Effort         string
	CWD            string
	Prompt         string
	Sandbox        string
	Grace          string
	MaxRun         string
	KeepRuns       *int
	Enabled        *bool
	CreatedBy      string
}

// JobView is the read projection returned by List, Get, and Create.
type JobView struct {
	Definition      Definition
	ContentHash     string
	NextOccurrences []time.Time
	TargetSession   string
	FailStreak      int
	PausedBy        string
	RepairError     string
	ActiveRun       *Run
	LastRun         *Run
}

// CreateResult reports whether Service.Create created a new job or updated an
// existing job matched by declaration_key.
type CreateResult struct {
	Job     JobView
	Outcome string
}

// Service owns schedule CRUD, lexical enabled toggling, manual run delegation,
// and delete semantics shared by hub RPCs and the Manager schedule tool.
type Service struct {
	dir      string
	store    *Store
	loop     *Loop
	writeMu  sync.Mutex
	stateMu  sync.Mutex
	onChange func(jobID, reason string)
}

// SetOnChange registers an optional callback invoked after definition
// mutations (create, update, set_enabled, delete) so hub transports can
// broadcast updates to connected clients.
func (s *Service) SetOnChange(fn func(jobID, reason string)) {
	s.stateMu.Lock()
	s.onChange = fn
	s.stateMu.Unlock()
}

func (s *Service) notifyChange(jobID, reason string) {
	s.stateMu.Lock()
	fn := s.onChange
	s.stateMu.Unlock()
	if fn != nil {
		fn(jobID, reason)
	}
}

// NewService constructs a Service backed by schedules directory dir, state
// store, and dispatch loop.
func NewService(dir string, store *Store, loop *Loop) *Service {
	if dir == "" && loop != nil {
		dir = loop.dir
	}
	if store == nil && loop != nil {
		store = loop.store
	}
	return &Service{
		dir:   dir,
		store: store,
		loop:  loop,
	}
}

// List returns views for all valid schedule definitions in lexical id order.
func (s *Service) List(ctx context.Context) ([]JobView, error) {
	views, _, err := s.ListWithWarnings(ctx)
	return views, err
}

// ListWithWarnings returns views for all valid schedule definitions in lexical
// id order alongside definition-file and read-only state warnings from the same
// single directory and state read.
func (s *Service) ListWithWarnings(ctx context.Context) ([]JobView, []string, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	defs, fileErrs := s.loadEffectiveDefinitions()
	st, roErr := s.loadStateForReadWithReason()
	now := s.now()

	views := make([]JobView, 0, len(defs))
	for _, def := range defs {
		views = append(views, s.buildView(def, st.Jobs[def.ID], now))
	}
	var warnings []string
	for _, fe := range fileErrs {
		warnings = append(warnings, fe.Error())
	}
	if roErr != nil {
		warnings = append(warnings, roErr.Error())
	}
	return views, warnings, nil
}

// Get returns the view for a single schedule definition by id.
func (s *Service) Get(ctx context.Context, id string) (JobView, error) {
	if err := ctx.Err(); err != nil {
		return JobView{}, err
	}
	if !isValidJobID(id) {
		return JobView{}, fmt.Errorf("%w: invalid job id %q", ErrValidation, id)
	}
	def, err := s.loadEffectiveDefinition(id)
	if err != nil {
		return JobView{}, err
	}
	st := s.loadStateForRead()
	return s.buildView(def, st.Jobs[def.ID], s.now()), nil
}

// loadEffectiveDefinition reads id's TOML definition or, on a non-missing
// parse/validation error, falls back to the loop's cached last-good definition
// with any root `enabled = false` override applied.
func (s *Service) loadEffectiveDefinition(id string) (Definition, error) {
	path := s.jobPath(id)
	def, err := LoadDefinition(path)
	if err == nil {
		return def, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return Definition{}, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	if s.loop != nil {
		if cached, ok := s.loop.CachedDefinition(id); ok {
			if re := ReadRootEnabled(path); re != nil && !*re {
				cached.Enabled = false
			}
			return cached, nil
		}
	}
	return Definition{}, err
}

// Create creates a new schedule job with a minted sch_ id, or updates the
// existing job when in.DeclarationKey matches an existing job. Upserts
// preserve enabled and fail_streak unless in.Enabled is explicitly set, and
// rewrite paused_file_hash when preserving a pause so the loop does not treat
// the upsert itself as a resuming hand edit.
func (s *Service) Create(ctx context.Context, in JobInput) (res CreateResult, retErr error) {
	if err := ctx.Err(); err != nil {
		return CreateResult{}, err
	}
	defer func() {
		if retErr == nil && res.Job.Definition.ID != "" {
			s.notifyChange(res.Job.Definition.ID, res.Outcome)
		}
	}()

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	now := s.now().Truncate(time.Second)

	var existing *Definition
	if in.DeclarationKey != "" {
		defs, _ := s.loadEffectiveDefinitions()
		for i := range defs {
			if defs[i].DeclarationKey == in.DeclarationKey {
				cp := defs[i]
				existing = &cp
				break
			}
		}
	}

	if existing != nil {
		return s.upsertLocked(ctx, existing, in, now)
	}
	return s.createNewLocked(in, now)
}

func (s *Service) createNewLocked(in JobInput, now time.Time) (CreateResult, error) {
	id, err := s.mintJobID()
	if err != nil {
		return CreateResult{}, err
	}
	createdBy := in.CreatedBy
	if createdBy == "" {
		createdBy = "user"
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}

	def, err := buildDefinition(id, in, enabled, createdBy, now)
	if err != nil {
		return CreateResult{}, fmt.Errorf("%w: %w", ErrValidation, err)
	}
	if err := s.requireWritableState(); err != nil {
		return CreateResult{}, err
	}

	path := s.jobPath(id)
	if err := writeDefinitionFile(path, def); err != nil {
		return CreateResult{}, err
	}
	_ = os.Chtimes(path, now, now)

	hash, mtime, _ := fileHashAndMtime(path)
	var js *JobState
	if s.loop != nil {
		js, err = s.loop.confirmCreated(def, hash, mtime, now)
	} else {
		js, err = s.mutateJob(id, def.KeepRuns, func(cur *JobState) bool {
			cur.LastSlot = now
			if !def.Enabled {
				cur.PausedBy = PausedByUser
				cur.PausedFileHash = hash
			}
			return true
		})
	}
	if err != nil {
		return CreateResult{}, err
	}

	return CreateResult{
		Job:     s.buildView(def, js, now),
		Outcome: CreateOutcomeCreated,
	}, nil
}

func (s *Service) upsertLocked(ctx context.Context, existing *Definition, in JobInput, now time.Time) (CreateResult, error) {
	enabled := existing.Enabled
	if in.Enabled != nil {
		enabled = *in.Enabled
	}

	def, err := buildDefinition(existing.ID, in, enabled, existing.CreatedBy, existing.CreatedAt)
	if err != nil {
		return CreateResult{}, fmt.Errorf("%w: %w", ErrValidation, err)
	}
	if err := s.requireWritableState(); err != nil {
		return CreateResult{}, err
	}

	path := s.jobPath(def.ID)
	if s.loop != nil {
		js, err := s.loop.confirmUpdated(ctx, def, path, in.Enabled, !existing.Enabled, now)
		if err != nil {
			return CreateResult{}, err
		}
		return CreateResult{
			Job:     s.buildView(def, js, now),
			Outcome: CreateOutcomeUpdated,
		}, nil
	}

	if err := writeDefinitionFile(path, def); err != nil {
		return CreateResult{}, err
	}
	hash, _, _ := fileHashAndMtime(path)

	js, err := s.mutateJob(def.ID, def.KeepRuns, func(cur *JobState) bool {
		switch {
		case in.Enabled == nil:
			// Preserve enabled, fail_streak, and pause state; update
			// paused_file_hash so the upsert's file change is not misread as a
			// resuming hand edit on the next tick.
			if cur.PausedBy != "" {
				cur.PausedFileHash = hash
				return true
			}
			return false
		case *in.Enabled:
			if cur.PausedBy != "" || !existing.Enabled {
				clearPauseAndRebase(cur, now)
				return true
			}
			return false
		default:
			cur.PausedBy = PausedByUser
			cur.PausedFileHash = hash
			return true
		}
	})
	if err != nil {
		return CreateResult{}, err
	}

	return CreateResult{
		Job:     s.buildView(def, js, now),
		Outcome: CreateOutcomeUpdated,
	}, nil
}

// Update replaces the entire definition for id using the same validation path
// as Create. Creation metadata (created_by, created_at) is preserved.
func (s *Service) Update(ctx context.Context, id string, in JobInput) (retErr error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !isValidJobID(id) {
		return fmt.Errorf("%w: invalid job id %q", ErrValidation, id)
	}
	defer func() {
		if retErr == nil {
			s.notifyChange(id, "updated")
		}
	}()

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	path := s.jobPath(id)
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: %s", ErrNotFound, id)
		}
		return err
	}

	now := s.now().Truncate(time.Second)
	existing, existingErr := LoadDefinition(path)
	if existingErr != nil && s.loop != nil {
		if cached, ok := s.loop.CachedDefinition(id); ok {
			existing = cached
			existingErr = nil
		}
	}
	createdBy := in.CreatedBy
	createdAt := now
	wasDisabled := false
	if existingErr == nil {
		createdBy = existing.CreatedBy
		createdAt = existing.CreatedAt
		wasDisabled = !existing.Enabled
	} else if createdBy == "" {
		createdBy = "user"
	}

	if in.DeclarationKey != "" {
		defs, _ := s.loadEffectiveDefinitions()
		for _, other := range defs {
			if other.ID != id && other.DeclarationKey == in.DeclarationKey {
				return fmt.Errorf("%w: %w: %q already claimed by %s", ErrValidation, ErrDuplicateDeclarationKey, in.DeclarationKey, other.ID)
			}
		}
	}

	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	def, err := buildDefinition(id, in, enabled, createdBy, createdAt)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrValidation, err)
	}
	if err := s.requireWritableState(); err != nil {
		return err
	}

	if s.loop != nil {
		enabledFlag := def.Enabled
		_, err := s.loop.confirmUpdated(ctx, def, path, &enabledFlag, wasDisabled, now)
		return err
	}

	if err := writeDefinitionFile(path, def); err != nil {
		return err
	}
	hash, _, _ := fileHashAndMtime(path)

	_, err = s.mutateJob(id, def.KeepRuns, func(cur *JobState) bool {
		if def.Enabled {
			if cur.PausedBy != "" || wasDisabled {
				clearPauseAndRebase(cur, now)
				return true
			}
			return false
		}
		cur.PausedBy = PausedByUser
		cur.PausedFileHash = hash
		return true
	})
	return err
}

// Delete removes the job's definition file first so no new slot can fire, then
// delegates live-run cancellation and in-flight dispatch settling to Loop.Cancel.
func (s *Service) Delete(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !isValidJobID(id) {
		return fmt.Errorf("%w: invalid job id %q", ErrValidation, id)
	}
	if err := s.requireWritableState(); err != nil {
		return err
	}

	path := s.jobPath(id)
	var (
		prev          loadedJob
		hadPrev       bool
		cancelPrev    loadedJob
		cancelHadPrev bool
	)
	s.writeMu.Lock()
	if _, err := os.Stat(path); err != nil {
		s.writeMu.Unlock()
		if errors.Is(err, os.ErrNotExist) {
			if s.loop != nil && s.store != nil {
				st, loadErr := s.store.Load()
				if loadErr != nil {
					return loadErr
				}
				if js := st.Jobs[id]; js != nil && js.ActiveRun != nil {
					return s.loop.cancelDeleted(ctx, id, loadedJob{}, false)
				}
			}
			return fmt.Errorf("%w: %s", ErrNotFound, id)
		}
		return err
	}
	if s.loop != nil {
		prev, hadPrev = s.loop.beginDelete(id)
		cancelPrev, cancelHadPrev = prev, hadPrev
		if !hadPrev {
			if def, loadErr := LoadDefinition(path); loadErr == nil {
				cancelPrev = loadedJob{def: def}
				cancelHadPrev = true
			}
		}
		if cancelHadPrev {
			s.loop.persistDeleteTargetRef(id, cancelPrev.def)
		}
	}
	err := os.Remove(path)
	if err != nil && s.loop != nil {
		s.loop.rollbackDelete(id, prev, hadPrev)
	}
	s.writeMu.Unlock()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: %s", ErrNotFound, id)
		}
		return err
	}

	if s.loop != nil {
		cancelErr := s.loop.cancelDeleted(ctx, id, cancelPrev, cancelHadPrev)
		s.notifyChange(id, "deleted")
		return cancelErr
	}
	s.notifyChange(id, "deleted")
	return nil
}

// RunNow loads the job definition and delegates manual execution to Loop.RunNow,
// preserving typed refusal errors (ErrActiveRun, ErrTargetBusy, ErrTargetMissing).
func (s *Service) RunNow(ctx context.Context, id string) (Run, error) {
	if err := ctx.Err(); err != nil {
		return Run{}, err
	}
	if !isValidJobID(id) {
		return Run{}, fmt.Errorf("%w: invalid job id %q", ErrValidation, id)
	}
	def, err := s.loadEffectiveDefinition(id)
	if err != nil {
		return Run{}, err
	}
	if s.loop == nil {
		return Run{}, errors.New("schedule loop is not configured")
	}
	return s.loop.RunNow(ctx, def)
}

// SetEnabled patches only the root `enabled` key in the job's TOML file and
// updates pause state in state.json (clearing streak/user pauses and rebasing
// last_slot to now when enabling).
func (s *Service) SetEnabled(ctx context.Context, id string, enabled bool) (retErr error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !isValidJobID(id) {
		return fmt.Errorf("%w: invalid job id %q", ErrValidation, id)
	}
	defer func() {
		if retErr == nil {
			s.notifyChange(id, "enabled_changed")
		}
	}()

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	path := s.jobPath(id)
	prevDef, loadErr := LoadDefinition(path)
	if loadErr != nil {
		if errors.Is(loadErr, os.ErrNotExist) {
			return fmt.Errorf("%w: %s", ErrNotFound, id)
		}
		if enabled {
			return loadErr
		}
	}
	if err := s.requireWritableState(); err != nil {
		return err
	}

	if err := SetEnabledFile(path, enabled); err != nil {
		return err
	}
	hash, mtime, _ := fileHashAndMtime(path)
	now := s.now().Truncate(time.Second)

	keepRuns := prevDef.KeepRuns
	var updatedJob *loadedJob
	if loadErr != nil {
		keepRuns = 0
	} else {
		patchedDef := prevDef
		patchedDef.Enabled = enabled
		if loaded, err := buildLoadedJob(patchedDef, hash, mtime); err == nil {
			updatedJob = &loaded
		}
	}

	if s.loop != nil {
		if enabled {
			return s.loop.confirmEnabled(id, hash, keepRuns, !prevDef.Enabled, now, updatedJob)
		}
		return s.loop.confirmDisabled(ctx, id, hash, keepRuns, updatedJob)
	}

	_, err := s.mutateJob(id, keepRuns, func(cur *JobState) bool {
		if enabled {
			if cur.PausedBy != "" || !prevDef.Enabled {
				clearPauseAndRebase(cur, now)
				return true
			}
			return false
		}
		cur.PausedBy = PausedByUser
		cur.PausedFileHash = hash
		return true
	})
	return err
}

// Runs returns a newest-first page of terminal run records for id.
func (s *Service) Runs(ctx context.Context, id string, limit, offset int) ([]Run, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !isValidJobID(id) {
		return nil, fmt.Errorf("%w: invalid job id %q", ErrValidation, id)
	}
	if limit < 0 || offset < 0 {
		return nil, fmt.Errorf("%w: limit and offset must be non-negative", ErrValidation)
	}
	if limit == 0 {
		limit = DefaultKeepRuns
	}

	st, roErr := s.loadStateForReadWithReason()
	js := st.Jobs[id]
	if js == nil {
		if roErr != nil {
			return nil, roErr
		}
		if _, err := os.Stat(s.jobPath(id)); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
			}
			return nil, err
		}
		return []Run{}, nil
	}

	if offset >= len(js.Runs) {
		return []Run{}, nil
	}
	end := offset + min(limit, len(js.Runs)-offset)
	out := make([]Run, end-offset)
	copy(out, js.Runs[offset:end])
	return out, nil
}

func (s *Service) now() time.Time {
	if s.loop != nil && s.loop.adapter != nil {
		return s.loop.adapter.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) jobPath(id string) string {
	return filepath.Join(s.dir, id+".toml")
}

// loadEffectiveDefinitions merges the loop's cached last-good definitions for
// any files that failed to parse or validate on disk while preserving fileErrs.
func (s *Service) loadEffectiveDefinitions() ([]Definition, []FileError) {
	defs, fileErrs := LoadDir(s.dir)
	if s.loop == nil || len(fileErrs) == 0 {
		return defs, fileErrs
	}
	seen := make(map[string]bool, len(defs))
	for _, def := range defs {
		seen[def.ID] = true
	}
	merged := false
	for _, fe := range fileErrs {
		if !strings.HasSuffix(fe.Path, ".toml") {
			continue
		}
		id := strings.TrimSuffix(filepath.Base(fe.Path), ".toml")
		if seen[id] {
			continue
		}
		cached, ok := s.loop.CachedDefinition(id)
		if !ok {
			continue
		}
		if fe.RootEnabled != nil && !*fe.RootEnabled {
			cached.Enabled = false
		}
		defs = append(defs, cached)
		seen[id] = true
		merged = true
	}
	if merged {
		slices.SortFunc(defs, func(a, b Definition) int {
			return cmp.Compare(a.ID, b.ID)
		})
	}
	return defs, fileErrs
}

func (s *Service) mintJobID() (string, error) {
	for {
		id := NewJobID()
		_, err := os.Stat(s.jobPath(id))
		if errors.Is(err, os.ErrNotExist) {
			return id, nil
		}
		if err != nil {
			return "", fmt.Errorf("stat schedule dir: %w", err)
		}
	}
}

func (s *Service) loadStateForRead() State {
	st, _ := s.loadStateForReadWithReason()
	return st
}

func (s *Service) loadStateForReadWithReason() (State, error) {
	if s.store == nil {
		return emptyState(), nil
	}
	st, roErr := s.store.Load()
	if st.Jobs == nil {
		st.Jobs = make(map[string]*JobState)
	}
	return st, roErr
}

func (s *Service) requireWritableState() error {
	if s.store == nil {
		return nil
	}
	_, roErr := s.store.Load()
	return roErr
}

func (s *Service) mutateJob(jobID string, keepRuns int, fn func(js *JobState) bool) (*JobState, error) {
	if s.loop != nil {
		return s.loop.mutateJob(jobID, keepRuns, fn)
	}
	if s.store == nil {
		js := &JobState{}
		fn(js)
		return js, nil
	}

	s.stateMu.Lock()
	defer s.stateMu.Unlock()

	if keepRuns >= 1 {
		s.store.SetKeepRuns(jobID, keepRuns)
	}
	st, roErr := s.store.Load()
	if roErr != nil {
		return nil, roErr
	}
	js := st.Jobs[jobID]
	if js == nil {
		js = &JobState{}
		st.Jobs[jobID] = js
	}
	if !fn(js) {
		return cloneJobState(js), nil
	}
	if err := s.store.Save(st); err != nil {
		return nil, err
	}
	return cloneJobState(js), nil
}

func (s *Service) buildView(def Definition, js *JobState, now time.Time) JobView {
	hash, mtime, _ := fileHashAndMtime(s.jobPath(def.ID))
	view := JobView{
		Definition:  def,
		ContentHash: hash,
	}

	after := now
	if js != nil && js.LastSlot.After(after) {
		after = js.LastSlot
	}
	if js == nil || js.LastSlot.IsZero() {
		if anchor := maxTime(def.CreatedAt, mtime); anchor.After(after) {
			after = anchor
		}
	}
	if cron, err := ParseCron(def.Cron); err == nil {
		if loc, err := time.LoadLocation(def.Timezone); err == nil {
			var out []time.Time
			paused := !def.Enabled || (js != nil && js.PausedBy != "")
			if !paused {
				anchor := maxTime(def.CreatedAt, mtime)
				if js != nil && !js.LastSlot.IsZero() {
					anchor = js.LastSlot
				}
				if !anchor.IsZero() && anchor.Before(now) {
					lo := anchor
					if minAnchor := now.Add(-def.Grace).Add(-time.Second); minAnchor.After(lo) {
						lo = minAnchor
					}
					if due, _ := cron.Occurrences(lo, now, loc, 1); len(due) > 0 && now.Sub(due[0]) <= def.Grace {
						out = append(out, due[0])
					}
				}
			}
			out = append(out, nextOccurrences(cron, loc, after, nextOccurrencesCount-len(out))...)
			view.NextOccurrences = out
		}
	}

	if js != nil {
		view.TargetSession = js.TargetSession
		view.FailStreak = js.FailStreak
		view.PausedBy = js.PausedBy
		view.RepairError = js.RepairError
		if js.ActiveRun != nil {
			ar := *js.ActiveRun
			view.ActiveRun = &ar
		}
		if len(js.Runs) > 0 {
			lr := js.Runs[0]
			view.LastRun = &lr
		}
	}
	return view
}

func nextOccurrences(cron CronSchedule, loc *time.Location, after time.Time, count int) []time.Time {
	out := make([]time.Time, 0, count)
	cur := after
	for len(out) < count {
		next := cron.Next(cur, loc)
		if next.IsZero() {
			break
		}
		out = append(out, next)
		cur = next
	}
	return out
}

func isValidJobID(id string) bool {
	return jobIDPattern.MatchString(id) && !strings.Contains(id, "..")
}

func buildDefinition(id string, in JobInput, enabled bool, createdBy string, createdAt time.Time) (Definition, error) {
	def := Definition{
		ID:             id,
		Name:           id,
		Enabled:        enabled,
		Cron:           in.Cron,
		Timezone:       in.Timezone,
		Session:        DefaultSession,
		Model:          in.Model,
		Effort:         in.Effort,
		CWD:            in.CWD,
		Prompt:         in.Prompt,
		Sandbox:        in.Sandbox,
		Grace:          DefaultGrace,
		MaxRun:         DefaultMaxRun,
		KeepRuns:       DefaultKeepRuns,
		DeclarationKey: in.DeclarationKey,
		CreatedBy:      createdBy,
		CreatedAt:      createdAt.UTC(),
	}
	if strings.TrimSpace(in.Name) != "" {
		def.Name = in.Name
	}
	if in.Session != "" {
		def.Session = in.Session
	}
	if in.Grace != "" {
		d, err := time.ParseDuration(in.Grace)
		if err != nil {
			return Definition{}, fmt.Errorf("grace: %w", err)
		}
		def.Grace = d
	}
	if in.MaxRun != "" {
		d, err := time.ParseDuration(in.MaxRun)
		if err != nil {
			return Definition{}, fmt.Errorf("max_run: %w", err)
		}
		def.MaxRun = d
	}
	if in.KeepRuns != nil {
		def.KeepRuns = *in.KeepRuns
	}
	if err := validate(def); err != nil {
		return Definition{}, err
	}
	return def, nil
}

type tomlDefinition struct {
	ID             string `toml:"id"`
	Name           string `toml:"name"`
	Enabled        bool   `toml:"enabled"`
	Cron           string `toml:"cron"`
	Timezone       string `toml:"timezone"`
	Session        string `toml:"session"`
	Model          string `toml:"model,omitempty"`
	Effort         string `toml:"effort,omitempty"`
	CWD            string `toml:"cwd,omitempty"`
	Prompt         string `toml:"prompt"`
	Sandbox        string `toml:"sandbox,omitempty"`
	Grace          string `toml:"grace"`
	MaxRun         string `toml:"max_run"`
	KeepRuns       int    `toml:"keep_runs"`
	DeclarationKey string `toml:"declaration_key,omitempty"`
	CreatedBy      string `toml:"created_by"`
	CreatedAt      string `toml:"created_at,omitempty"`
}

func writeDefinitionFile(path string, def Definition) error {
	doc := tomlDefinition{
		ID:             def.ID,
		Name:           def.Name,
		Enabled:        def.Enabled,
		Cron:           def.Cron,
		Timezone:       def.Timezone,
		Session:        def.Session,
		Model:          def.Model,
		Effort:         def.Effort,
		CWD:            def.CWD,
		Prompt:         def.Prompt,
		Sandbox:        def.Sandbox,
		Grace:          FormatDuration(def.Grace),
		MaxRun:         FormatDuration(def.MaxRun),
		KeepRuns:       def.KeepRuns,
		DeclarationKey: def.DeclarationKey,
		CreatedBy:      def.CreatedBy,
	}
	if !def.CreatedAt.IsZero() {
		doc.CreatedAt = def.CreatedAt.UTC().Format(time.RFC3339)
	}

	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(doc); err != nil {
		return fmt.Errorf("encode schedule %s: %w", def.ID, err)
	}
	if err := os.MkdirAll(filepath.Dir(path), stateDirMode); err != nil {
		return fmt.Errorf("create schedule dir: %w", err)
	}
	if err := fsatomic.Write(path, buf.Bytes(), stateFileMode); err != nil && !errors.Is(err, fsatomic.ErrPublished) {
		return fmt.Errorf("write schedule %s: %w", path, err)
	}
	return nil
}

func FormatDuration(d time.Duration) string {
	if d > 0 && d%time.Hour == 0 {
		return fmt.Sprintf("%dh", d/time.Hour)
	}
	if d > 0 && d%time.Minute == 0 {
		return fmt.Sprintf("%dm", d/time.Minute)
	}
	return d.String()
}
