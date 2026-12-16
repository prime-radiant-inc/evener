package schedule

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

const (
	tickInterval           = 5 * time.Second
	failStreakLimit        = 5
	adapterCallTimeout     = 30 * time.Second
	adapterDispatchTimeout = 3 * time.Minute
)

type loadedJob struct {
	def       Definition
	cron      CronSchedule
	loc       *time.Location
	fileMtime time.Time
}

type Loop struct {
	dir         string
	store       *Store
	adapter     Adapter
	passSem     chan struct{}
	callTimeout time.Duration
	mu          sync.Mutex
	runMu       sync.Mutex
	started     bool
	cancel      context.CancelFunc
	done        chan struct{}
	onChange    func()
	logger      *slog.Logger
}

func (l *Loop) adapterCallContext(ctx context.Context) (context.Context, context.CancelFunc) {
	timeout := l.callTimeout
	if timeout <= 0 {
		timeout = adapterCallTimeout
	}
	return context.WithTimeout(ctx, timeout)
}

func (l *Loop) adapterDispatchContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, adapterDispatchTimeout)
}

func (l *Loop) SetOnChange(fn func()) { l.mu.Lock(); l.onChange = fn; l.mu.Unlock() }

func (l *Loop) SetLogger(logger *slog.Logger) { l.mu.Lock(); l.logger = logger; l.mu.Unlock() }

func (l *Loop) logTickError(ctx context.Context, err error) {
	if err == nil || ctx.Err() != nil || errors.Is(err, context.Canceled) {
		return
	}
	l.mu.Lock()
	logger := l.logger
	l.mu.Unlock()
	if logger != nil {
		logger.Warn("schedule tick failed", "error", err)
	}
}
func (l *Loop) notifyChange() {
	l.mu.Lock()
	fn := l.onChange
	l.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func NewLoop(dir string, store *Store, adapter Adapter) *Loop {
	return &Loop{dir: dir, store: store, adapter: adapter, passSem: make(chan struct{}, 1)}
}

func (l *Loop) Start(ctx context.Context) {
	l.runMu.Lock()
	if l.started {
		l.runMu.Unlock()
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithCancel(ctx)
	l.cancel, l.done, l.started = cancel, make(chan struct{}), true
	l.runMu.Unlock()
	go l.run(runCtx)
}

func (l *Loop) Stop() {
	l.runMu.Lock()
	cancel, done, started := l.cancel, l.done, l.started
	l.runMu.Unlock()
	if !started {
		return
	}
	cancel()
	<-done
}

func (l *Loop) run(ctx context.Context) {
	defer close(l.done)
	l.logTickError(ctx, l.Tick(ctx))
	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			l.logTickError(ctx, l.Tick(ctx))
		}
	}
}

func (l *Loop) acquirePass(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case l.passSem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *Loop) releasePass() { <-l.passSem }
func (l *Loop) Tick(ctx context.Context) error {
	if err := l.acquirePass(ctx); err != nil {
		return err
	}
	defer l.releasePass()
	st, roErr := l.store.Load()
	if roErr != nil {
		return roErr
	}
	jobs := l.refreshDefinitions()
	var errs []error
	now := l.adapter.Now().UTC().Truncate(time.Second)
	for _, jobID := range sortedKeys(st.Jobs) {
		js := st.Jobs[jobID]
		if js == nil || (js.ActiveRun == nil && js.Pending == nil) {
			continue
		}
		if _, exists := jobs[jobID]; exists {
			continue
		}
		if l.jobFileMissing(jobID) {
			if err := l.cancelLocked(ctx, jobID); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		if js.ActiveRun != nil && js.ActiveRun.Status == StatusRunning {
			// Pass KeepRuns=0 so settling an active run while its TOML is
			// broken does not truncate history below an unreadable keep_runs.
			fallback := loadedJob{def: Definition{ID: jobID, MaxRun: DefaultMaxRun}}
			if _, err := l.settleRunning(ctx, fallback, js, now); err != nil {
				errs = append(errs, err)
			}
		}
	}
	for _, id := range sortedKeys(jobs) {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		if err := l.tickJob(ctx, jobs[id]); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (l *Loop) tickJob(ctx context.Context, job loadedJob) error {
	now := l.adapter.Now().UTC().Truncate(time.Second)
	js, err := l.loadJobState(job.def.ID)
	if err != nil {
		return err
	}
	if js.ActiveRun != nil && js.ActiveRun.Status == StatusRunning {
		if js, err = l.settleRunning(ctx, job, js, now); err != nil {
			return err
		}
	}
	if js.Pending != nil && js.ActiveRun == nil {
		if !job.def.Enabled {
			_, err = l.cancelPendingJob(job.def, now, ReasonDisabled)
			return err
		}
		anchor := definitionSlotAnchor(job.def.CreatedAt, job.fileMtime)
		if !anchor.IsZero() && !js.Pending.Slot.After(anchor) {
			if js, err = l.cancelPendingJob(job.def, now, ReasonSuperseded); err != nil {
				return err
			}
		}
	}
	if !job.def.Enabled || js.PausedBy != "" {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if js.Pending != nil && now.Sub(js.Pending.Slot) > job.def.Grace {
		pending := *js.Pending
		if err := l.recordTerminalOutcome(job.def, &pending, pending.Slot, StatusMissed, ReasonGraceExpired, "", now); err != nil {
			return err
		}
		if js, err = l.loadJobState(job.def.ID); err != nil {
			return err
		}
	}
	if js.Pending != nil {
		slot := job.cron.LatestSlot(jobSlotAnchor(job.def.CreatedAt, job.fileMtime, js, now), now, job.loc)
		if !slot.IsZero() && slot.After(js.Pending.Slot) {
			if err := l.recordTerminalOutcome(job.def, nil, slot, StatusSkipped, ReasonOverlapSkip, "", now); err != nil {
				return err
			}
		}
		if js.ActiveRun != nil {
			return nil
		}
		pending := *js.Pending
		_, err = l.dispatchJob(ctx, job.def, js, pending.Slot, false, now)
		return err
	}
	slot := job.cron.LatestSlot(jobSlotAnchor(job.def.CreatedAt, job.fileMtime, js, now), now, job.loc)
	switch {
	case slot.IsZero():
		return nil
	case js.ActiveRun != nil:
		return l.recordTerminalOutcome(job.def, nil, slot, StatusSkipped, ReasonOverlapSkip, "", now)
	case now.Sub(slot) > job.def.Grace:
		return l.recordTerminalOutcome(job.def, nil, slot, StatusMissed, ReasonGraceExpired, "", now)
	}
	_, err = l.dispatchJob(ctx, job.def, js, slot, false, now)
	return err
}

func (l *Loop) RunNow(ctx context.Context, job Definition) (Run, error) {
	if err := validate(job); err != nil {
		return Run{}, err
	}
	if err := l.acquirePass(ctx); err != nil {
		return Run{}, err
	}
	defer l.releasePass()
	if l.jobFileMissing(job.ID) {
		return Run{}, fmt.Errorf("%w: %s", ErrNotFound, job.ID)
	}
	js, err := l.loadJobState(job.ID)
	if err != nil {
		return Run{}, err
	}
	if js.ActiveRun != nil {
		return Run{}, fmt.Errorf("%w: %w", ErrActiveRun, ErrTargetBusy)
	}
	if js.Pending != nil {
		return Run{}, ErrTargetBusy
	}
	now := l.adapter.Now().UTC().Truncate(time.Second)
	return l.dispatchJob(ctx, job, js, now, true, now)
}

func (l *Loop) Cancel(ctx context.Context, jobID string) error {
	if err := l.acquirePass(ctx); err != nil {
		return err
	}
	defer l.releasePass()
	return l.cancelLocked(ctx, jobID)
}

func (l *Loop) cancelLocked(ctx context.Context, jobID string) error {
	st, roErr := l.store.Load()
	if roErr != nil {
		return roErr
	}
	js := st.Jobs[jobID]
	if js == nil {
		return nil
	}
	if js.ActiveRun == nil {
		if js.Pending == nil {
			return nil
		}
		_, err := l.mutateJob(jobID, 0, func(cur *JobState) bool {
			if cur.Pending == nil {
				return false
			}
			cur.Pending = nil
			return true
		})
		return err
	}
	def, loadErr := LoadDefinition(filepath.Join(l.dir, jobID+".toml"))
	if loadErr != nil {
		// Pass KeepRuns=0 when the definition cannot be read so archiving the
		// cancellation does not truncate history below an unreadable keep_runs.
		def = Definition{ID: jobID}
	}
	return l.cancelLockedWithKeepRuns(ctx, def, js)
}

func (l *Loop) cancelLockedWithKeepRunsAndDrop(ctx context.Context, jobID string, keepRuns int, dropState bool) error {
	st, roErr := l.store.Load()
	if roErr != nil {
		return roErr
	}
	js := st.Jobs[jobID]
	if js != nil && js.ActiveRun != nil {
		def := Definition{ID: jobID, KeepRuns: keepRuns}
		if err := l.cancelLockedWithKeepRuns(ctx, def, js); err != nil {
			return err
		}
	}
	if dropState {
		stNow, err := l.store.Load()
		if err == nil {
			if cur, ok := stNow.Jobs[jobID]; ok && (cur == nil || cur.ActiveRun == nil) {
				delete(stNow.Jobs, jobID)
				return l.store.Save(stNow)
			}
		}
	}
	return nil
}

func (l *Loop) cancelLockedWithKeepRuns(ctx context.Context, def Definition, js *JobState) error {
	run := *js.ActiveRun
	finalStatus, finalErr := StatusCancelled, ""
	if ref := refForRun(def, js, &run); run.Status == StatusRunning && ref != "" {
		readCtx, cancelRead := l.adapterCallContext(ctx)
		target, readErr := l.adapter.ReadTarget(readCtx, ref)
		cancelRead()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if readErr != nil && !errors.Is(readErr, ErrTargetMissing) {
			return readErr
		}
		needPoll := false
		if readErr == nil && target.Exists {
			if sameActiveTurn(run, target) {
				intCtx, cancelInt := l.adapterCallContext(ctx)
				intErr := l.adapter.Interrupt(intCtx, ref, cmp.Or(run.InstanceID, target.InstanceID), def.ID+"|"+run.RunID+"|cancel")
				cancelInt()
				if ctx.Err() != nil {
					return ctx.Err()
				}
				switch {
				case intErr == nil, errors.Is(intErr, ErrTargetMissing):
				case errors.Is(intErr, ErrInterruptConflict):
					needPoll = true
				default:
					return intErr
				}
			} else {
				needPoll = true
			}
		}
		if needPoll {
			pollCtx, cancelPoll := l.adapterCallContext(ctx)
			rs, pollErr := l.adapter.PollTurn(pollCtx, ref, run.SessionID, run.TurnID)
			cancelPoll()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if pollErr != nil && !errors.Is(pollErr, ErrTargetMissing) {
				return pollErr
			}
			if pollErr == nil {
				if terminal, ok := mapTurnStatus(rs.Status); ok {
					finalStatus, finalErr = terminal, rs.Error
				} else if rs.Status == StatusRunning && !rs.DaemonDead {
					return ErrActiveRun
				}
			}
		}
	}
	if _, err := l.finishRun(def, run.RunID, finalStatus, "", finalErr, l.adapter.Now().UTC().Truncate(time.Second)); err != nil {
		return err
	}
	if js.Pending != nil {
		_, err := l.mutateJob(def.ID, def.KeepRuns, func(cur *JobState) bool {
			if cur.Pending == nil {
				return false
			}
			cur.Pending = nil
			return true
		})
		return err
	}
	return nil
}

func (l *Loop) cancelPendingJob(def Definition, now time.Time, reason string) (*JobState, error) {
	return l.mutateJob(def.ID, def.KeepRuns, func(cur *JobState) bool {
		return cancelPendingAttempt(cur, now, reason)
	})
}

func (l *Loop) refreshDefinitions() map[string]loadedJob {
	defs, _ := LoadDir(l.dir)
	loaded := make(map[string]loadedJob, len(defs))
	for _, def := range defs {
		info, err := os.Stat(filepath.Join(l.dir, def.ID+".toml"))
		if err != nil {
			continue
		}
		cron, err := ParseCron(def.Cron)
		if err != nil {
			continue
		}
		loc, err := time.LoadLocation(def.Timezone)
		if err != nil {
			continue
		}
		loaded[def.ID] = loadedJob{def: def, cron: cron, loc: loc, fileMtime: info.ModTime().UTC()}
	}
	return loaded
}

func (l *Loop) jobFileMissing(jobID string) bool {
	_, err := os.Stat(filepath.Join(l.dir, jobID+".toml"))
	return errors.Is(err, os.ErrNotExist)
}

func (l *Loop) loadJobState(jobID string) (*JobState, error) {
	st, roErr := l.store.Load()
	if roErr != nil {
		return nil, roErr
	}
	if st.Jobs[jobID] == nil {
		return &JobState{}, nil
	}
	return st.Jobs[jobID], nil
}

func (l *Loop) mutateJob(jobID string, keepRuns int, fn func(js *JobState) bool) (*JobState, error) {
	js, changed, err := mutateStoreJob(l.store, jobID, keepRuns, fn)
	if err == nil && changed {
		l.notifyChange()
	}
	return js, err
}

func mutateStoreJob(store *Store, jobID string, keepRuns int, fn func(js *JobState) bool) (*JobState, bool, error) {
	st, roErr := store.Load()
	if roErr != nil {
		return nil, false, roErr
	}
	js := st.Jobs[jobID]
	if js == nil {
		js = &JobState{}
		st.Jobs[jobID] = js
	}
	changed := fn(js)
	if keepRuns > 0 && len(js.Runs) > keepRuns {
		js.Runs = js.Runs[:keepRuns]
		changed = true
	}
	if keepRuns > 0 && len(js.Notices) > keepRuns {
		js.Notices = js.Notices[:keepRuns]
		changed = true
	}
	if !changed {
		return js, false, nil
	}
	if err := store.Save(st); err != nil {
		return nil, false, err
	}
	return js, true, nil
}

func jobSlotAnchor(createdAt, fileMtime time.Time, js *JobState, fallback time.Time) time.Time {
	anchor := definitionSlotAnchor(createdAt, fileMtime)
	if js != nil && !js.LastSlot.IsZero() {
		if js.LastSlot.After(anchor) {
			anchor = js.LastSlot
		}
	}
	if !anchor.IsZero() {
		return anchor.UTC()
	}
	return fallback
}

func definitionSlotAnchor(createdAt, fileMtime time.Time) time.Time {
	var anchor time.Time
	if fileMtime.After(anchor) {
		anchor = fileMtime
	}
	if createdAt.After(anchor) {
		anchor = createdAt
	}
	return anchor
}

func nextFireTime(def Definition, js *JobState, now time.Time) time.Time {
	cron, err := ParseCron(def.Cron)
	if err != nil {
		return time.Time{}
	}
	loc, err := time.LoadLocation(def.Timezone)
	if err != nil {
		return time.Time{}
	}
	anchor := jobSlotAnchor(def.CreatedAt, time.Time{}, js, now)
	if due := cron.LatestSlot(anchor, now, loc); !due.IsZero() && now.Sub(due) <= def.Grace {
		return due
	}
	return cron.Next(maxTime(now, anchor), loc)
}

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }

func cancelPendingAttempt(cur *JobState, now time.Time, reason string) bool {
	if cur.Pending == nil {
		return false
	}
	pending := *cur.Pending
	run := Run{RunID: pending.RunID, Slot: pending.Slot, Status: StatusCancelled, Reason: reason, EndedAt: now}
	notice := Notice{Kind: NoticeKindBlocked, Slot: pending.Slot, At: now, Reason: reason, RunID: pending.RunID}
	cur.Runs = append([]Run{run}, cur.Runs...)
	advanceLastSlot(cur, pending.Slot)
	cur.Pending = nil
	addNotice(cur, notice)
	return true
}

func applyEnabledTransition(wasEnabled, enabled, explicitEnable bool, now time.Time) func(*JobState) bool {
	return func(cur *JobState) bool {
		changed := false
		if !enabled && cur.Pending != nil {
			changed = cancelPendingAttempt(cur, now, ReasonDisabled) || changed
		}
		if enabled && (!wasEnabled || (explicitEnable && cur.PausedBy != "")) {
			if cur.Pending != nil {
				cancelPendingAttempt(cur, now, ReasonDisabled)
			}
			cur.PausedBy, cur.FailStreak, cur.LastSlot, cur.Pending = "", 0, now, nil
			return true
		}
		return changed
	}
}
