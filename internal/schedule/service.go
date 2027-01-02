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
	PreserveSandbox                                                                   bool
}

type JobView struct { // read projection returned by List, Get, and Create
	Definition      Definition
	NextOccurrences []time.Time
	TargetSession   string
	FailStreak      int
	PausedBy        string
	ActiveRun       *Run
	LastRun         *Run
	Pending         *PendingAttempt
	LastNotice      *Notice
}

type Service struct { // owns CRUD, enabled toggling, manual runs, and deletes
	dir      string
	store    *Store
	loop     *Loop
	writeMu  sync.Mutex
	stateMu  sync.Mutex
	onChange func()
}

func (s *Service) SetOnChange(fn func()) { // registers a callback invoked after definition mutations
	s.stateMu.Lock()
	s.onChange = fn
	s.stateMu.Unlock()
}

func (s *Service) notifyChange() {
	s.stateMu.Lock()
	fn := s.onChange
	s.stateMu.Unlock()
	if fn != nil {
		fn()
	}
}

func NewService(dir string, store *Store, loop *Loop) *Service { // constructs a Service backed by dir, store, and loop
	if loop != nil {
		dir, store = cmp.Or(dir, loop.dir), cmp.Or(store, loop.store)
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
	for _, def := range defs {
		// An unreadable binding is not the same as a reset state file.
		if roErr != nil && callerProject(ctx) != nil && def.Session == SessionSticky {
			continue
		}
		js := st.Jobs[def.ID]
		if s.loop.authorizeJob(ctx, def, js, false) == nil {
			views = append(views, s.buildView(def, js, now))
		}
	}
	if callerProject(ctx) != nil {
		return views, nil, ctx.Err()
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

func (s *Service) Get(ctx context.Context, id string) (JobView, error) { // returns the view for one definition by id
	if err := validateIDCall(ctx, id); err != nil {
		return JobView{}, err
	}
	st, roErr := s.loadState()
	def, err := s.loadJob(ctx, id, st.Jobs[id], false)
	if err != nil {
		return JobView{}, err
	}
	if roErr != nil && callerProject(ctx) != nil && def.Session == SessionSticky {
		return JobView{}, ErrNotFound
	}
	return s.buildView(def, st.Jobs[def.ID], s.now()), nil
}

func (s *Service) loadJob(ctx context.Context, id string, js *JobState, mutate bool) (Definition, error) {
	def, err := LoadDefinition(s.jobPath(id))
	if err != nil {
		if callerProject(ctx) != nil {
			return Definition{}, ErrNotFound
		}
		return Definition{}, notFoundOrErr(id, err)
	}
	return def, s.loop.authorizeJob(ctx, def, js, mutate)
}

// Create mints a new sch_ id, writes its definition, and starts fresh state.
func (s *Service) Create(ctx context.Context, in JobInput) (JobView, error) {
	if err := ctx.Err(); err != nil {
		return JobView{}, err
	}
	if s.loop != nil {
		if err := s.loop.acquirePass(ctx); err != nil {
			return JobView{}, err
		}
		defer s.loop.releasePass()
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
	def.Project = callerProject(ctx)
	if err := s.loop.authorizeJob(ctx, def, nil, true); err != nil {
		return JobView{}, err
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
		return true
	})
	if err != nil {
		return JobView{}, err
	}
	s.notifyChange()
	return s.buildView(def, js, now), nil
}

// Update replaces the definition for id, preserving created_by and created_at.
// Omitting Enabled preserves existing.Enabled without unpausing a streak pause.
func (s *Service) Update(ctx context.Context, id string, in JobInput) error {
	explicitEnable := in.Enabled != nil && *in.Enabled
	return s.updateDefinition(ctx, id, explicitEnable, func(existing Definition) (Definition, error) {
		enabled := existing.Enabled
		if in.Enabled != nil {
			enabled = *in.Enabled
		}
		effectiveIn := in
		if effectiveIn.PreserveSandbox && strings.TrimSpace(effectiveIn.Sandbox) == "" && existing.Sandbox != "" {
			session := strings.TrimSpace(effectiveIn.Session)
			if session == "" || session == SessionSticky || session == SessionFresh {
				effectiveIn.Sandbox = existing.Sandbox
			}
		}
		def, err := buildDefinition(id, effectiveIn, enabled, existing.CreatedBy, existing.CreatedAt)
		if err != nil {
			return Definition{}, fmt.Errorf("%w: %w", ErrValidation, err)
		}
		if effectiveIn.PreserveSandbox && existing.Sandbox == SandboxOff && def.Sandbox == SandboxOff &&
			(def.Prompt != existing.Prompt || def.CWD != existing.CWD || def.Model != existing.Model || def.Effort != existing.Effort || def.Session != existing.Session) {
			return Definition{}, fmt.Errorf("%w: cannot change prompt or launch settings on an unsandboxed job through the Manager; edit the job TOML file directly", ErrValidation)
		}
		def.Project = callerProject(ctx)
		return def, nil
	})
}

// SetEnabled rewrites enabled in the definition file. Enabling clears any pause
// and fail streak and rebases last_slot; disabling only flips the file. Invalid
// TOML returns ErrValidation.
func (s *Service) SetEnabled(ctx context.Context, id string, enabled bool) error {
	return s.updateDefinition(ctx, id, enabled, func(existing Definition) (Definition, error) {
		existing.Enabled = enabled
		return existing, nil
	})
}

func (s *Service) updateDefinition(ctx context.Context, id string, explicitEnable bool, build func(Definition) (Definition, error)) error {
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
	st, roErr := s.loadState()
	if roErr != nil && callerProject(ctx) != nil {
		return roErr
	}
	existing, err := s.loadJob(ctx, id, st.Jobs[id], true)
	if err != nil {
		return err
	}
	now := s.now().Truncate(time.Second)
	def, err := build(existing)
	if err != nil {
		return err
	}
	if roErr != nil {
		return roErr
	}
	if err := s.loop.authorizeJob(ctx, def, st.Jobs[id], true); err != nil {
		return err
	}
	if err := writeDefinitionFile(s.jobPath(id), def); err != nil {
		return err
	}
	_ = os.Chtimes(s.jobPath(id), now, now)
	if _, err := s.mutateJob(id, def.KeepRuns, applyEnabledTransition(existing.Enabled, def.Enabled, explicitEnable, now)); err != nil {
		return err
	}
	s.notifyChange()
	return nil
}

// Delete removes the definition file and cancels any live run.
func (s *Service) Delete(ctx context.Context, id string) error {
	if err := validateIDCall(ctx, id); err != nil {
		return err
	}
	if s.loop != nil {
		if err := s.loop.acquirePass(ctx); err != nil {
			return err
		}
		defer s.loop.releasePass()
	}
	keepRuns, err := s.removeDefinition(ctx, id)
	if err != nil {
		return err
	}
	if s.loop != nil {
		if err := s.loop.cancelLockedWithKeepRunsAndDrop(ctx, id, keepRuns, true); err != nil {
			return err
		}
	} else {
		s.removeJobState(id)
	}
	s.notifyChange()
	return nil
}

func (s *Service) removeDefinition(ctx context.Context, id string) (int, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	st, err := s.loadState()
	if err != nil {
		return 0, err
	}
	def, loadErr := s.loadJob(ctx, id, st.Jobs[id], true)
	if callerProject(ctx) != nil {
		if loadErr != nil {
			return 0, loadErr
		}
		if js := st.Jobs[id]; js.hasTurnToCancel() {
			if err := s.loop.cancelLockedWithKeepRuns(ctx, def, js); err != nil {
				return 0, err
			}
		}
	}
	return def.KeepRuns, notFoundOrErr(id, os.Remove(s.jobPath(id)))
}

func (s *Service) removeJobState(id string) {
	if s.store == nil {
		return
	}
	st, err := s.store.Load()
	if err != nil {
		return
	}
	js, ok := st.Jobs[id]
	if !ok || (js != nil && js.ActiveRun != nil) {
		return
	}
	delete(st.Jobs, id)
	_ = s.store.Save(st)
}

func (s *Service) RunNow(ctx context.Context, id string) (Run, error) { // delegates a manual execution to Loop.RunNow
	if s.loop == nil {
		return Run{}, errors.New("schedule loop is not configured")
	}
	return s.loop.RunNow(ctx, id)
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
	js := st.Jobs[id]
	if callerProject(ctx) != nil {
		if roErr != nil {
			return nil, ErrReadOnly
		}
		if js != nil {
			// This snapshot belongs to Runs, which never returns notices.
			js.Notices = nil
		}
		if _, err := s.loadJob(ctx, id, js, false); err != nil {
			return nil, err
		}
	}
	if js != nil {
		if offset < len(js.Runs) {
			end := offset + min(limit, len(js.Runs)-offset)
			return append([]Run(nil), js.Runs[offset:end]...), nil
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
	view := JobView{Definition: def}
	if cron, err := ParseCron(def.Cron); err == nil {
		if loc, err := time.LoadLocation(def.Timezone); err == nil {
			view.NextOccurrences = nextOccurrences(cron, maxTime(now, def.CreatedAt), loc, nextOccurrencesCount)
		}
	}
	if js != nil {
		view.TargetSession, view.FailStreak, view.PausedBy = js.TargetSession, js.FailStreak, js.PausedBy
		if js.ActiveRun != nil {
			ar := *js.ActiveRun
			view.ActiveRun = &ar
		}
		if js.Pending != nil {
			p := *js.Pending
			view.Pending = &p
		}
		if len(js.Runs) > 0 {
			lr := js.Runs[0]
			view.LastRun = &lr
		}
		if len(js.Notices) > 0 {
			n := js.Notices[0]
			view.LastNotice = &n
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
