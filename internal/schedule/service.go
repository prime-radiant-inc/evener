package schedule

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/BurntSushi/toml"
	"primeradiant.com/evener/execsupport/fsatomic"
)

const nextOccurrencesCount = 3

var (
	ErrNotFound   = errors.New("schedule job not found")
	ErrValidation = errors.New("invalid schedule definition")
)

type JobInput struct { // fields accepted by Create and Update
	Name, Cron, Timezone, Session, Model, Effort, CWD, Prompt, Sandbox, Grace, MaxRun string
	KeepRuns                                                                          *int
	Enabled                                                                           *bool
	CreatedBy                                                                         string
}
type JobView struct { // read projection returned by List, Get, and Create
	Definition      Definition
	ContentHash     string
	NextOccurrences []time.Time
	TargetSession   string
	FailStreak      int
	PausedBy        string
	ActiveRun       *Run
	LastRun         *Run
}
type Service struct { // owns CRUD, enabled toggling, manual runs, and deletes
	dir      string
	store    *Store
	loop     *Loop
	writeMu  sync.Mutex
	stateMu  sync.Mutex
	onChange func(jobID, reason string)
}

func (s *Service) SetOnChange(fn func(jobID, reason string)) { // registers a callback invoked after definition mutations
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
func NewService(dir string, store *Store, loop *Loop) *Service { // constructs a Service backed by dir, store, and loop
	if loop != nil {
		if dir == "" {
			dir = loop.dir
		}
		if store == nil {
			store = loop.store
		}
	}
	return &Service{dir: dir, store: store, loop: loop}
}
func (s *Service) ListWithWarnings(ctx context.Context) ([]JobView, []string, error) { // returns views plus warnings for invalid files and state
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	defs, fileErrs := LoadDir(s.dir)
	st, roErr := s.loadState()
	now := s.now()
	views := make([]JobView, 0, len(defs))
	defIDs := make(map[string]bool, len(defs))
	for _, def := range defs {
		defIDs[def.ID] = true
		views = append(views, s.buildView(def, st.Jobs[def.ID], now))
	}
	var warnings []string
	for _, fe := range fileErrs {
		warnings = append(warnings, fe.Error())
	}
	if roErr != nil {
		warnings = append(warnings, roErr.Error())
	}
	for _, jobID := range sortedKeys(st.Jobs) {
		if defIDs[jobID] {
			continue
		}
		if js := st.Jobs[jobID]; js != nil && js.ActiveRun != nil {
			warnings = append(warnings, fmt.Sprintf("schedule %s has an uncancelled %s run while its definition is absent or invalid", jobID, js.ActiveRun.Status))
		}
	}
	return views, warnings, nil
}
func (s *Service) Get(ctx context.Context, id string) (JobView, error) { // returns the view for one definition by id
	if err := validateIDCall(ctx, id); err != nil {
		return JobView{}, err
	}
	def, err := LoadDefinition(s.jobPath(id))
	if err != nil {
		return JobView{}, notFoundOrErr(id, err)
	}
	st, _ := s.loadState()
	return s.buildView(def, st.Jobs[def.ID], s.now()), nil
}

// Create mints a new sch_ id, writes its definition, and starts fresh state.
func (s *Service) Create(ctx context.Context, in JobInput) (JobView, error) {
	if err := ctx.Err(); err != nil {
		return JobView{}, err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	now := s.now().Truncate(time.Second)
	id := NewJobID()
	enabled := in.Enabled == nil || *in.Enabled
	def, err := buildDefinition(id, in, enabled, cmp.Or(in.CreatedBy, "user"), now)
	if err != nil {
		return JobView{}, fmt.Errorf("%w: %w", ErrValidation, err)
	}
	if _, err := s.loadState(); err != nil {
		return JobView{}, err
	}
	if err := writeDefinitionFile(s.jobPath(id), def); err != nil {
		return JobView{}, err
	}
	_ = os.Chtimes(s.jobPath(id), now, now)
	js, err := s.mutateJob(id, def.KeepRuns, func(cur *JobState) bool {
		cur.LastSlot = now
		if !def.Enabled {
			cur.PausedBy = PausedByUser
		}
		return true
	})
	if err != nil {
		return JobView{}, err
	}
	s.committed(id, "created")
	return s.buildView(def, js, now), nil
}

// Update replaces the definition for id, preserving created_by and created_at.
// Omitting Enabled preserves existing.Enabled without unpausing a streak pause.
func (s *Service) Update(ctx context.Context, id string, in JobInput) error {
	explicitEnable := in.Enabled != nil && *in.Enabled
	return s.updateDefinition(ctx, id, "updated", explicitEnable, func(existing Definition) (Definition, error) {
		enabled := existing.Enabled
		if in.Enabled != nil {
			enabled = *in.Enabled
		}
		def, err := buildDefinition(id, in, enabled, existing.CreatedBy, existing.CreatedAt)
		if err != nil {
			return Definition{}, fmt.Errorf("%w: %w", ErrValidation, err)
		}
		return def, nil
	})
}

// SetEnabled rewrites enabled in the definition file. Enabling clears any pause
// and fail streak and rebases last_slot; disabling records a user pause. Invalid
// TOML returns ErrValidation.
func (s *Service) SetEnabled(ctx context.Context, id string, enabled bool) error {
	return s.updateDefinition(ctx, id, "enabled_changed", enabled, func(existing Definition) (Definition, error) {
		existing.Enabled = enabled
		return existing, nil
	})
}
func (s *Service) updateDefinition(ctx context.Context, id, reason string, explicitEnable bool, build func(Definition) (Definition, error)) error {
	if err := validateIDCall(ctx, id); err != nil {
		return err
	}
	if s.loop != nil {
		if err := s.loop.acquirePass(ctx); err != nil {
			return err
		}
		defer s.loop.releasePass()
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	existing, err := LoadDefinition(s.jobPath(id))
	if err != nil {
		return notFoundOrErr(id, err)
	}
	now := s.now().Truncate(time.Second)
	def, err := build(existing)
	if err != nil {
		return err
	}
	if _, err := s.loadState(); err != nil {
		return err
	}
	if err := writeDefinitionFile(s.jobPath(id), def); err != nil {
		return err
	}
	if _, err := s.mutateJob(id, def.KeepRuns, applyEnabledTransition(existing.Enabled, def.Enabled, explicitEnable, now)); err != nil {
		return err
	}
	s.committed(id, reason)
	return nil
}

// Delete removes the definition file, then cancels any live run. A retry with
// the file already gone still attempts cancellation.
func (s *Service) Delete(ctx context.Context, id string) error {
	if err := validateIDCall(ctx, id); err != nil {
		return err
	}
	if _, err := s.loadState(); err != nil {
		return err
	}
	s.writeMu.Lock()
	err := os.Remove(s.jobPath(id))
	s.writeMu.Unlock()
	missing := errors.Is(err, os.ErrNotExist)
	if err != nil && !missing {
		return notFoundOrErr(id, err)
	}
	st, _ := s.loadState()
	hadRun := st.Jobs[id] != nil && st.Jobs[id].ActiveRun != nil
	if s.loop != nil {
		if err := s.loop.Cancel(ctx, id); err != nil {
			return err
		}
	}
	if missing && !hadRun {
		return fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	s.notifyChange(id, "deleted")
	return nil
}
func (s *Service) RunNow(ctx context.Context, id string) (Run, error) { // delegates a manual execution to Loop.RunNow
	if err := validateIDCall(ctx, id); err != nil {
		return Run{}, err
	}
	def, err := LoadDefinition(s.jobPath(id))
	if err != nil {
		return Run{}, notFoundOrErr(id, err)
	}
	if s.loop == nil {
		return Run{}, errors.New("schedule loop is not configured")
	}
	return s.loop.RunNow(ctx, def)
}
func (s *Service) Runs(ctx context.Context, id string, limit, offset int) ([]Run, error) { // returns a newest-first page of terminal run records for id
	if err := validateIDCall(ctx, id); err != nil {
		return nil, err
	}
	if limit < 0 || offset < 0 {
		return nil, fmt.Errorf("%w: limit and offset must be non-negative", ErrValidation)
	}
	if limit == 0 {
		limit = DefaultKeepRuns
	}
	st, roErr := s.loadState()
	if js := st.Jobs[id]; js != nil {
		if offset < len(js.Runs) {
			return append([]Run(nil), js.Runs[offset:min(offset+limit, len(js.Runs))]...), nil
		}
		return []Run{}, nil
	}
	if roErr != nil {
		return nil, roErr
	}
	if _, err := os.Stat(s.jobPath(id)); err != nil {
		return nil, notFoundOrErr(id, err)
	}
	return []Run{}, nil
}
func (s *Service) committed(id, reason string) { // wakes the loop and notifies listeners
	if s.loop != nil {
		s.loop.wake()
	}
	s.notifyChange(id, reason)
}
func (s *Service) now() time.Time {
	if s.loop != nil && s.loop.adapter != nil {
		return s.loop.adapter.Now().UTC()
	}
	return time.Now().UTC()
}
func (s *Service) jobPath(id string) string { return filepath.Join(s.dir, id+".toml") }
func (s *Service) loadState() (State, error) {
	if s.store == nil {
		return emptyState(), nil
	}
	st, err := s.store.Load()
	if st.Jobs == nil {
		st.Jobs = make(map[string]*JobState)
	}
	return st, err
}
func (s *Service) mutateJob(jobID string, keepRuns int, fn func(*JobState) bool) (*JobState, error) {
	if s.loop != nil {
		return s.loop.mutateJob(jobID, keepRuns, fn)
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	js, _, err := mutateStoreJob(s.store, jobID, keepRuns, fn)
	return js, err
}
func (s *Service) buildView(def Definition, js *JobState, now time.Time) JobView {
	hash, mtime, _ := fileHashAndMtime(s.jobPath(def.ID))
	view := JobView{Definition: def, ContentHash: hash}
	if cron, err := ParseCron(def.Cron); err == nil {
		if loc, err := time.LoadLocation(def.Timezone); err == nil {
			for cur := maxTime(now, jobSlotAnchor(def.CreatedAt, mtime, js, time.Time{})); len(view.NextOccurrences) < nextOccurrencesCount; {
				next := cron.Next(cur, loc)
				if next.IsZero() {
					break
				}
				view.NextOccurrences = append(view.NextOccurrences, next)
				cur = next
			}
		}
	}
	if js != nil {
		view.TargetSession, view.FailStreak, view.PausedBy = js.TargetSession, js.FailStreak, js.PausedBy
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
func validateIDCall(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !isValidJobID(id) {
		return fmt.Errorf("%w: invalid job id %q", ErrValidation, id)
	}
	return nil
}
func notFoundOrErr(id string, err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	return err
}
func isValidJobID(id string) bool {
	return jobIDPattern.MatchString(id) && !strings.Contains(id, "..")
}
func buildDefinition(id string, in JobInput, enabled bool, createdBy string, createdAt time.Time) (Definition, error) {
	def := Definition{
		ID: id, Name: cmp.Or(in.Name, id), Enabled: enabled, Cron: in.Cron, Timezone: in.Timezone,
		Session: cmp.Or(in.Session, DefaultSession), Model: in.Model, Effort: in.Effort,
		CWD: in.CWD, Prompt: in.Prompt, Sandbox: in.Sandbox, Grace: DefaultGrace,
		MaxRun: DefaultMaxRun, KeepRuns: DefaultKeepRuns, CreatedBy: createdBy, CreatedAt: createdAt.UTC(),
	}
	var err error
	if def.Grace, err = parseOptionalDuration(in.Grace, "grace", DefaultGrace); err != nil {
		return Definition{}, err
	}
	if def.MaxRun, err = parseOptionalDuration(in.MaxRun, "max_run", DefaultMaxRun); err != nil {
		return Definition{}, err
	}
	if in.KeepRuns != nil {
		def.KeepRuns = *in.KeepRuns
	}
	if err := validate(def); err != nil {
		return Definition{}, err
	}
	return def, nil
}
func parseOptionalDuration(raw, field string, fallback time.Duration) (time.Duration, error) {
	d, err := time.ParseDuration(cmp.Or(raw, fallback.String()))
	if err != nil {
		return 0, fmt.Errorf("%s: %w", field, err)
	}
	return d, nil
}

type tomlDefinition struct {
	ID        string `toml:"id"`
	Name      string `toml:"name"`
	Enabled   bool   `toml:"enabled"`
	Cron      string `toml:"cron"`
	Timezone  string `toml:"timezone"`
	Session   string `toml:"session"`
	Model     string `toml:"model,omitempty"`
	Effort    string `toml:"effort,omitempty"`
	CWD       string `toml:"cwd,omitempty"`
	Prompt    string `toml:"prompt"`
	Sandbox   string `toml:"sandbox,omitempty"`
	Grace     string `toml:"grace"`
	MaxRun    string `toml:"max_run"`
	KeepRuns  int    `toml:"keep_runs"`
	CreatedBy string `toml:"created_by"`
	CreatedAt string `toml:"created_at,omitempty"`
}

func writeDefinitionFile(path string, def Definition) error {
	doc := tomlDefinition{
		ID: def.ID, Name: def.Name, Enabled: def.Enabled, Cron: def.Cron, Timezone: def.Timezone,
		Session: def.Session, Model: def.Model, Effort: def.Effort, CWD: def.CWD, Prompt: def.Prompt,
		Sandbox: def.Sandbox, Grace: FormatDuration(def.Grace), MaxRun: FormatDuration(def.MaxRun),
		KeepRuns: def.KeepRuns, CreatedBy: def.CreatedBy, CreatedAt: FormatUTCTime(def.CreatedAt),
	}
	data, err := toml.Marshal(doc)
	if err != nil {
		return fmt.Errorf("encode schedule %s: %w", def.ID, err)
	}
	if err := os.MkdirAll(filepath.Dir(path), stateDirMode); err != nil {
		return fmt.Errorf("create schedule dir: %w", err)
	}
	if err := fsatomic.Write(path, data, stateFileMode); err != nil && !errors.Is(err, fsatomic.ErrPublished) {
		return fmt.Errorf("write schedule %s: %w", path, err)
	}
	return nil
}
func FormatDuration(d time.Duration) string { // renders d as hours or minutes when exact
	if d > 0 && d%time.Hour == 0 {
		return fmt.Sprintf("%dh", d/time.Hour)
	}
	if d > 0 && d%time.Minute == 0 {
		return fmt.Sprintf("%dm", d/time.Minute)
	}
	return d.String()
}
