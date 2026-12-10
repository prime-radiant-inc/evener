package schedule

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"primeradiant.com/evener/appwire"
)

const (
	maxTickInterval       = 60 * time.Second
	activeRunPollInterval = 5 * time.Second
	minWakeInterval       = time.Second
	collapseCap           = 1000
	failStreakLimit       = 5
)

type loadedJob struct {
	def       Definition
	cron      CronSchedule
	loc       *time.Location
	fileMtime time.Time
}

// Loop owns scheduled-job evaluation, dispatch, reconciliation, and manual runs.
// passSem serializes passes so no Store lock is held across an Adapter RPC.
type Loop struct {
	dir      string
	store    *Store
	adapter  Adapter
	passSem  chan struct{}
	mu       sync.Mutex
	jobs     map[string]loadedJob
	runMu    sync.Mutex
	started  bool
	cancel   context.CancelFunc
	done     chan struct{}
	wakeCh   chan struct{}
	onChange func(jobID, reason string)
}

// SetOnChange registers a callback invoked after durable run-state transitions.
func (l *Loop) SetOnChange(fn func(jobID, reason string)) {
	l.mu.Lock()
	l.onChange = fn
	l.mu.Unlock()
}
func (l *Loop) notifyChange(jobID, reason string) {
	l.mu.Lock()
	fn := l.onChange
	l.mu.Unlock()
	if fn != nil {
		fn(jobID, reason)
	}
}

// NewLoop constructs a loop reading definitions from dir and persisting state.
func NewLoop(dir string, store *Store, adapter Adapter) *Loop {
	return &Loop{
		dir: dir, store: store, adapter: adapter,
		passSem: make(chan struct{}, 1),
		jobs:    make(map[string]loadedJob),
		wakeCh:  make(chan struct{}, 1),
	}
}

// Start launches the background goroutine, reconciling once before ticking.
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

// Stop terminates the background goroutine and waits for it to exit.
func (l *Loop) Stop() {
	l.runMu.Lock()
	if !l.started {
		l.runMu.Unlock()
		return
	}
	cancel, done := l.cancel, l.done
	l.runMu.Unlock()
	cancel()
	<-done
}
func (l *Loop) wake() {
	if l.wakeCh == nil {
		return
	}
	select {
	case l.wakeCh <- struct{}{}:
	default:
	}
}
func (l *Loop) run(ctx context.Context) {
	defer close(l.done)
	_ = l.Reconcile(ctx)
	for ctx.Err() == nil {
		_ = l.Tick(ctx)
		if ctx.Err() != nil {
			return
		}
		timer := time.NewTimer(l.nextWakeDelay())
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-l.wakeCh:
			timer.Stop()
		case <-timer.C:
		}
	}
}
func (l *Loop) nextWakeDelay() time.Duration {
	now := l.adapter.Now().UTC()
	st, roErr := l.store.Load()
	if roErr != nil {
		return maxTickInterval
	}
	l.mu.Lock()
	jobs := maps.Clone(l.jobs)
	l.mu.Unlock()
	best := maxTickInterval
	for _, j := range jobs {
		if !j.def.Enabled {
			continue
		}
		js := st.Jobs[j.def.ID]
		if js != nil && js.PausedBy != "" {
			continue
		}
		if next := j.cron.Next(jobSlotAnchor(j.def.CreatedAt, j.fileMtime, js, now), j.loc); !next.IsZero() {
			best = min(best, max(next.Sub(now), minWakeInterval))
		}
	}
	for _, js := range st.Jobs {
		if js == nil || js.ActiveRun == nil {
			continue
		}
		best = min(best, activeRunPollInterval)
	}
	return best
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

// Tick executes one dispatch pass in fixed three-step order per job.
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
	for _, jobID := range sortedKeys(st.Jobs) {
		js := st.Jobs[jobID]
		if js == nil || js.ActiveRun == nil {
			continue
		}
		if _, exists := jobs[jobID]; exists || !l.jobFileMissing(jobID) {
			continue
		}
		if err := l.cancelLocked(ctx, jobID, nil); err != nil {
			errs = append(errs, err)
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
	now := l.adapter.Now().UTC()
	js, err := l.loadJobState(job.def.ID)
	if err != nil {
		return err
	}
	// Step 1: settle a running run.
	if js.ActiveRun != nil && js.ActiveRun.Status == StatusRunning {
		if js, err = l.settleRunning(ctx, job, js, now); err != nil {
			return err
		}
	}
	// Step 2: retry or dispatch a pending run.
	if js.ActiveRun != nil && js.ActiveRun.Status == StatusPending {
		updated, settleErr := l.settlePending(ctx, job, js, now)
		if settleErr != nil {
			if ctx.Err() != nil || errors.Is(settleErr, ErrReadOnly) {
				return settleErr
			}
		} else {
			js = updated
		}
	}
	// Step 3: decide occurrences in (last_slot, now].
	if !job.def.Enabled || js.PausedBy != "" {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	last := jobSlotAnchor(job.def.CreatedAt, job.fileMtime, js, now)
	slots, collapsed := job.cron.Occurrences(last, now, job.loc, collapseCap)
	if len(slots) == 0 {
		return nil
	}
	slot := slots[0]
	if js.ActiveRun != nil {
		return l.recordSlotOutcome(job, slot, collapsed, StatusSkipped, ReasonOverlapSkip, now)
	}
	if now.Sub(slot) > job.def.Grace {
		return l.recordSlotOutcome(job, slot, collapsed, StatusMissed, ReasonGraceExpired, now)
	}
	claimed := false
	js, err = l.mutateJob(job.def.ID, job.def.KeepRuns, func(cur *JobState) bool {
		if cur.ActiveRun != nil || cur.PausedBy != "" {
			return false
		}
		cur.ActiveRun = &Run{
			RunID: NewRunID(), Slot: slot, CollapsedCount: collapsed,
			Status: StatusPending, Attempt: 1, MaxRun: job.def.MaxRun, Grace: job.def.Grace,
		}
		cur.LastSlot = slot
		claimed = true
		return true
	})
	if err != nil || !claimed {
		return err
	}
	_, err = l.dispatchPending(ctx, job, js, now)
	return err
}

func (l *Loop) settlePending(ctx context.Context, job loadedJob, js *JobState, now time.Time) (*JobState, error) {
	run := *js.ActiveRun
	landed, res, err := l.lookupLanded(ctx, job.def, js, run)
	if err != nil {
		return js, err
	}
	if landed {
		updated, _, err := l.adoptRunning(job, run, res, now)
		return updated, err
	}
	if run.Manual {
		return l.clearActiveRun(job.def.ID, job.def.KeepRuns, run.RunID)
	}
	if now.Sub(run.Slot) > job.def.Grace {
		return l.finishRun(job.def.ID, job.def.KeepRuns, job.def.Enabled, run.RunID, StatusMissed, ReasonGraceExpired, "", now)
	}
	if !job.def.Enabled || js.PausedBy != "" {
		return js, nil
	}
	return l.dispatchPending(ctx, job, js, now)
}

func (l *Loop) dispatchPending(ctx context.Context, job loadedJob, js *JobState, now time.Time) (*JobState, error) {
	run := *js.ActiveRun
	targetRef, isSticky := resolveDispatchTarget(job.def.Session, js.TargetSession)
	if targetRef == "" {
		return l.createAndAdopt(ctx, job, run, now)
	}
	target, readErr := l.adapter.ReadTarget(ctx, targetRef)
	if ctx.Err() != nil {
		return js, ctx.Err()
	}
	if errors.Is(readErr, ErrTargetMissing) || (readErr == nil && !target.Exists) {
		if isSticky {
			return l.createAndAdopt(ctx, job, run, now)
		}
		return l.finishRun(job.def.ID, job.def.KeepRuns, job.def.Enabled, run.RunID, StatusInterrupted, ReasonTargetMissing, "", now)
	}
	if readErr != nil {
		return js, nil //nolint:nilerr // adapter error is retried, not surfaced
	}
	if target.ResumeRequired {
		return l.finishRun(job.def.ID, job.def.KeepRuns, job.def.Enabled, run.RunID, StatusFailed, "", ErrLaunchRejected.Error()+": target session requires explicit user resume", now)
	}
	if target.Busy {
		return js, nil
	}
	return l.startTurnAndAdopt(ctx, job, run, targetRef, target.InstanceID, now)
}
func (l *Loop) startTurnAndAdopt(ctx context.Context, job loadedJob, run Run, targetRef, instanceID string, now time.Time) (*JobState, error) {
	res, err := l.adapter.StartTurn(ctx, turnInputFor(job.def, run, targetRef, instanceID))
	if err == nil {
		landed := landedTurn{ref: targetRef, sessionID: cmp.Or(res.SessionID, sessionIDFromRef(targetRef)), instanceID: res.InstanceID, turnID: res.TurnID}
		updated, _, mErr := l.adoptRunning(job, run, landed, now)
		return updated, mErr
	}
	return l.handleDispatchError(ctx, job, run, err, now)
}
func (l *Loop) createAndAdopt(ctx context.Context, job loadedJob, run Run, now time.Time) (*JobState, error) {
	res, err := l.adapter.CreateSession(ctx, launchInputFor(job.def, run))
	if err == nil {
		landed := landedTurn{
			ref: normalizeRef(res.Ref, res.SessionID), sessionID: cmp.Or(res.SessionID, sessionIDFromRef(res.Ref)),
			instanceID: res.InstanceID, turnID: res.TurnID,
		}
		updated, _, mErr := l.adoptRunning(job, run, landed, now)
		return updated, mErr
	}
	return l.handleDispatchError(ctx, job, run, err, now)
}
func (l *Loop) handleDispatchError(ctx context.Context, job loadedJob, run Run, err error, now time.Time) (*JobState, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	kd := job.def.KeepRuns
	switch {
	case errors.Is(err, ErrLaunchRejected):
		return l.finishRun(job.def.ID, kd, job.def.Enabled, run.RunID, StatusFailed, "", err.Error(), now)
	case errors.Is(err, ErrTargetBusy):
		return l.loadJobState(job.def.ID)
	case errors.Is(err, ErrMutationRejected):
		return l.mutateActiveRun(job.def.ID, job.def.KeepRuns, run.RunID, func(_ *JobState, ar *Run) bool {
			ar.Attempt++
			ar.TurnID = ""
			return true
		})
	case errors.Is(err, ErrTargetMissing):
		if job.def.Session == SessionSticky {
			return l.createAndAdopt(ctx, job, run, now)
		}
		return l.finishRun(job.def.ID, kd, job.def.Enabled, run.RunID, StatusInterrupted, ReasonTargetMissing, "", now)
	case errors.Is(err, ErrMutationUnknown):
		if landed, res, lookupErr := l.lookupLanded(ctx, job.def, &JobState{ActiveRun: &run}, run); lookupErr == nil {
			if landed {
				updated, _, mErr := l.adoptRunning(job, run, res, now)
				return updated, mErr
			}
			if res.ref != "" && job.def.Session == SessionSticky {
				return l.finishRunWithSticky(job.def.ID, kd, job.def.Enabled, run.RunID, StatusInterrupted, "", err.Error(), res.ref, now)
			}
		}
		return l.finishRun(job.def.ID, kd, job.def.Enabled, run.RunID, StatusInterrupted, "", err.Error(), now)
	}
	return l.loadJobState(job.def.ID)
}

func (l *Loop) settleRunning(ctx context.Context, job loadedJob, js *JobState, now time.Time) (*JobState, error) {
	run := *js.ActiveRun
	ref := refForRun(job.def, js, &run)
	rs, pollErr := l.adapter.PollTurn(ctx, ref, run.SessionID, run.TurnID)
	if ctx.Err() != nil {
		return js, ctx.Err()
	}
	if errors.Is(pollErr, ErrTargetMissing) {
		return l.finishRun(job.def.ID, job.def.KeepRuns, job.def.Enabled, run.RunID, StatusInterrupted, ReasonTargetMissing, "", now)
	}
	if pollErr == nil {
		if terminal, ok := mapTurnStatus(rs.Status); ok {
			return l.finishRun(job.def.ID, job.def.KeepRuns, job.def.Enabled, run.RunID, terminal, "", rs.Error, now)
		}
		if rs.DaemonDead {
			return l.finishRun(job.def.ID, job.def.KeepRuns, job.def.Enabled, run.RunID, StatusInterrupted, "", rs.Error, now)
		}
	}
	maxRun := cmp.Or(run.MaxRun, job.def.MaxRun, DefaultMaxRun)
	if run.StartedAt.IsZero() || now.Sub(run.StartedAt) < maxRun {
		return js, nil
	}
	target, readErr := l.adapter.ReadTarget(ctx, ref)
	if ctx.Err() != nil {
		return js, ctx.Err()
	}
	if errors.Is(readErr, ErrTargetMissing) || (readErr == nil && !target.Exists) {
		return l.finishRun(job.def.ID, job.def.KeepRuns, job.def.Enabled, run.RunID, StatusInterrupted, ReasonTargetMissing, "", now)
	}
	if readErr != nil {
		return js, nil //nolint:nilerr // adapter error is retried, not surfaced
	}
	if !sameActiveTurn(run, target) {
		return js, nil
	}
	intErr := l.adapter.Interrupt(ctx, ref, cmp.Or(run.InstanceID, target.InstanceID), interruptMutationID(job.def.ID, run.RunID, "max_run"))
	switch {
	case ctx.Err() != nil:
		return js, ctx.Err()
	case intErr == nil:
		return l.finishRun(job.def.ID, job.def.KeepRuns, job.def.Enabled, run.RunID, StatusInterrupted, "", "", now)
	case errors.Is(intErr, ErrInterruptConflict):
		return js, nil
	case errors.Is(intErr, ErrTargetMissing):
		return l.finishRun(job.def.ID, job.def.KeepRuns, job.def.Enabled, run.RunID, StatusInterrupted, ReasonTargetMissing, "", now)
	}
	return js, nil
}

type landedTurn struct {
	ref        string
	sessionID  string
	instanceID string
	turnID     string
}

func (l *Loop) lookupLanded(ctx context.Context, def Definition, js *JobState, run Run) (bool, landedTurn, error) {
	mutID := dispatchMutationID(def.ID, run)
	ref := refForRun(def, js, &run)
	if ref != "" {
		res, found, err := l.adapter.LookupTurn(ctx, ref, mutID)
		if err != nil && !errors.Is(err, ErrTargetMissing) {
			return false, landedTurn{}, err
		}
		if err == nil && found && strings.TrimSpace(res.TurnID) != "" {
			return true, landedTurn{ref: ref, sessionID: cmp.Or(res.SessionID, sessionIDFromRef(ref)), instanceID: res.InstanceID, turnID: res.TurnID}, nil
		}
	}
	if run.SessionID == "" {
		created, found, err := l.adapter.LookupCreated(ctx, mutID)
		if err != nil && !errors.Is(err, ErrTargetMissing) {
			return false, landedTurn{}, err
		}
		if err == nil && found {
			cRef := normalizeRef(created.Ref, created.SessionID)
			cSess := cmp.Or(created.SessionID, sessionIDFromRef(created.Ref))
			lt := landedTurn{ref: cRef, sessionID: cSess, instanceID: created.InstanceID, turnID: strings.TrimSpace(created.TurnID)}
			return lt.turnID != "", lt, nil
		}
	}
	return false, landedTurn{}, nil
}

func (l *Loop) finishRunWithSticky(jobID string, keepRuns int, enabled bool, runID, status, reason, errText, stickyRef string, now time.Time) (*JobState, error) {
	return l.mutateActiveRun(jobID, keepRuns, runID, func(cur *JobState, ar *Run) bool {
		if stickyRef != "" && cur.TargetSession == "" {
			cur.TargetSession = stickyRef
		}
		done := *ar
		done.Status, done.Reason, done.Error, done.EndedAt = status, reason, errText, now
		done.MaxRun, done.Grace = 0, 0
		cur.Runs = append([]Run{done}, cur.Runs...)
		cur.ActiveRun = nil
		switch status {
		case StatusSucceeded:
			cur.FailStreak = 0
		case StatusFailed, StatusInterrupted:
			cur.FailStreak++
			if cur.FailStreak >= failStreakLimit && cur.PausedBy == "" && enabled {
				cur.PausedBy = PausedByFailStreak
			}
		}
		return true
	})
}
func (l *Loop) adoptRunning(job loadedJob, run Run, res landedTurn, now time.Time) (*JobState, Run, error) {
	ref := res.ref
	if ref == "" {
		ref = normalizeRef("", res.sessionID)
	}
	var adopted Run
	updated, err := l.mutateActiveRun(job.def.ID, job.def.KeepRuns, run.RunID, func(cur *JobState, ar *Run) bool {
		ar.Status = StatusRunning
		ar.Ref = ref
		ar.SessionID = cmp.Or(res.sessionID, sessionIDFromRef(ref))
		ar.InstanceID = res.instanceID
		ar.TurnID = strings.TrimSpace(res.turnID)
		ar.StartedAt = now
		if job.def.Session == SessionSticky && ref != "" {
			cur.TargetSession = ref
		}
		adopted = *ar
		return true
	})
	return updated, adopted, err
}

func (l *Loop) finishRun(jobID string, keepRuns int, enabled bool, runID, status, reason, errText string, now time.Time) (*JobState, error) {
	return l.mutateActiveRun(jobID, keepRuns, runID, func(cur *JobState, ar *Run) bool {
		done := *ar
		done.Status, done.Reason, done.Error = status, reason, errText
		done.MaxRun, done.Grace, done.EndedAt = 0, 0, now
		cur.Runs = append([]Run{done}, cur.Runs...)
		cur.ActiveRun = nil
		switch status {
		case StatusSucceeded:
			cur.FailStreak = 0
		case StatusFailed, StatusInterrupted:
			cur.FailStreak++
			if enabled && cur.FailStreak >= failStreakLimit && cur.PausedBy == "" {
				cur.PausedBy = PausedByFailStreak
			}
		}
		return true
	})
}
func (l *Loop) recordSlotOutcome(job loadedJob, slot time.Time, collapsed int, status, reason string, now time.Time) error {
	_, err := l.mutateJob(job.def.ID, job.def.KeepRuns, func(cur *JobState) bool {
		cur.Runs = append([]Run{{
			RunID: NewRunID(), Slot: slot, CollapsedCount: collapsed,
			Status: status, Reason: reason, EndedAt: now,
		}}, cur.Runs...)
		cur.LastSlot = slot
		return true
	})
	return err
}
func (l *Loop) clearActiveRun(jobID string, keepRuns int, runID string) (*JobState, error) {
	return l.mutateActiveRun(jobID, keepRuns, runID, func(cur *JobState, _ *Run) bool {
		cur.ActiveRun = nil
		return true
	})
}

// Reconcile resolves live runs left in state.json after a hub restart.
func (l *Loop) Reconcile(ctx context.Context) error {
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
	for _, jobID := range sortedKeys(st.Jobs) {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		js := st.Jobs[jobID]
		if js == nil || js.ActiveRun == nil {
			continue
		}
		job, hasDef := jobs[jobID]
		if !hasDef {
			if l.jobFileMissing(jobID) {
				if err := l.cancelLocked(ctx, jobID, nil); err != nil {
					errs = append(errs, err)
				}
			}
			continue
		}
		now := l.adapter.Now().UTC()
		run := *js.ActiveRun
		switch run.Status {
		case StatusRunning:
			if _, err := l.settleRunning(ctx, job, js, now); err != nil {
				errs = append(errs, err)
			}
		case StatusPending:
			landed, res, err := l.lookupLanded(ctx, job.def, js, run)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			switch {
			case landed:
				if _, _, err := l.adoptRunning(job, run, res, now); err != nil {
					errs = append(errs, err)
				}
			case run.Manual:
				if res.ref != "" && job.def.Session == SessionSticky {
					_, _ = l.mutateJob(jobID, job.def.KeepRuns, func(cur *JobState) bool {
						if cur.TargetSession == "" {
							cur.TargetSession = res.ref
							return true
						}
						return false
					})
				}
				if _, err := l.clearActiveRun(jobID, job.def.KeepRuns, run.RunID); err != nil {
					errs = append(errs, err)
				}
			default:
				stickyRef := ""
				if job.def.Session == SessionSticky {
					stickyRef = res.ref
				}
				if _, err := l.finishRunWithSticky(jobID, job.def.KeepRuns, job.def.Enabled, run.RunID, StatusInterrupted, "", "", stickyRef, now); err != nil {
					errs = append(errs, err)
				}
			}
		}
	}
	return errors.Join(errs...)
}

// RunNow immediately dispatches a manual run without changing last_slot.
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
	targetRef, isSticky := resolveDispatchTarget(job.Session, js.TargetSession)
	var target Target
	if targetRef != "" {
		t, readErr := l.adapter.ReadTarget(ctx, targetRef)
		if errors.Is(readErr, ErrTargetMissing) || (readErr == nil && !t.Exists) {
			if !isSticky {
				return Run{}, ErrTargetMissing
			}
			targetRef = ""
		} else if readErr != nil {
			return Run{}, readErr
		} else if t.ResumeRequired {
			return Run{}, fmt.Errorf("%w: target session requires explicit user resume", ErrLaunchRejected)
		} else if t.Busy {
			return Run{}, ErrTargetBusy
		} else {
			target = t
		}
	}
	now := l.adapter.Now().UTC()
	run := Run{
		RunID: NewRunID(), Slot: now.Truncate(time.Second), Manual: true,
		Ref: targetRef, Status: StatusPending, Attempt: 1, MaxRun: job.MaxRun, Grace: job.Grace,
	}
	claimed := false
	if _, err := l.mutateJob(job.ID, job.KeepRuns, func(cur *JobState) bool {
		if cur.ActiveRun != nil {
			return false
		}
		cp := run
		cur.ActiveRun = &cp
		claimed = true
		return true
	}); err != nil {
		return Run{}, err
	}
	if !claimed {
		return Run{}, fmt.Errorf("%w: %w", ErrActiveRun, ErrTargetBusy)
	}
	loaded := loadedJob{def: job}
	var startErr error
	var landed landedTurn
	js = &JobState{ActiveRun: &run}
	if targetRef == "" {
		var created LaunchResult
		created, startErr = l.adapter.CreateSession(ctx, launchInputFor(job, run))
		landed = landedTurn{
			ref: normalizeRef(created.Ref, created.SessionID), sessionID: cmp.Or(created.SessionID, sessionIDFromRef(created.Ref)),
			instanceID: created.InstanceID, turnID: created.TurnID,
		}
	} else {
		var res TurnResult
		res, startErr = l.adapter.StartTurn(ctx, turnInputFor(job, run, targetRef, target.InstanceID))
		landed = landedTurn{
			ref: targetRef, sessionID: cmp.Or(res.SessionID, sessionIDFromRef(targetRef)),
			instanceID: res.InstanceID, turnID: res.TurnID,
		}
		js.TargetSession = targetRef
	}
	if startErr == nil {
		_, running, mErr := l.adoptRunning(loaded, run, landed, now)
		return running, mErr
	}
	if ctx.Err() != nil {
		return Run{}, ctx.Err()
	}
	if landed, res, lookupErr := l.lookupLanded(ctx, job, js, run); lookupErr == nil {
		if landed {
			_, running, mErr := l.adoptRunning(loaded, run, res, now)
			return running, mErr
		}
		if res.ref != "" && job.Session == SessionSticky {
			_, _ = l.mutateJob(job.ID, job.KeepRuns, func(cur *JobState) bool {
				if cur.TargetSession == "" {
					cur.TargetSession = res.ref
					return true
				}
				return false
			})
		}
	}
	_, _ = l.clearActiveRun(job.ID, job.KeepRuns, run.RunID)
	return Run{}, startErr
}

// Cancel waits for any in-flight pass, interrupts the recorded turn, and settles.
func (l *Loop) Cancel(ctx context.Context, jobID string) error {
	if err := l.acquirePass(ctx); err != nil {
		return err
	}
	defer l.releasePass()
	return l.cancelLocked(ctx, jobID, nil)
}
func (l *Loop) cancelLocked(ctx context.Context, jobID string, fallbackDef *Definition) error {
	st, roErr := l.store.Load()
	if roErr != nil {
		return roErr
	}
	js := st.Jobs[jobID]
	if js == nil || js.ActiveRun == nil {
		return nil
	}
	run := *js.ActiveRun
	var def Definition
	if j, ok := l.getJob(jobID); ok {
		def = j.def
	} else if fallbackDef != nil {
		def = *fallbackDef
	}
	finalStatus, finalErr := StatusCancelled, ""
	if run.Status == StatusRunning {
		ref := refForRun(def, js, &run)
		if ref != "" {
			target, readErr := l.adapter.ReadTarget(ctx, ref)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			needPoll := false
			if readErr == nil && target.Exists {
				if sameActiveTurn(run, target) {
					intErr := l.adapter.Interrupt(ctx, ref, cmp.Or(run.InstanceID, target.InstanceID), interruptMutationID(jobID, run.RunID, "cancel"))
					switch {
					case ctx.Err() != nil:
						return ctx.Err()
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
				if rs, pollErr := l.adapter.PollTurn(ctx, ref, run.SessionID, run.TurnID); pollErr == nil {
					if terminal, ok := mapTurnStatus(rs.Status); ok {
						finalStatus, finalErr = terminal, rs.Error
					}
				}
			}
		}
	}
	_, err := l.finishRun(jobID, def.KeepRuns, false, run.RunID, finalStatus, "", finalErr, l.adapter.Now().UTC())
	return err
}
func (l *Loop) refreshDefinitions() map[string]loadedJob {
	defs, _ := LoadDir(l.dir)
	loaded := make(map[string]loadedJob, len(defs))
	for _, def := range defs {
		path := filepath.Join(l.dir, def.ID+".toml")
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		j, err := buildLoadedJob(def, info.ModTime().UTC())
		if err != nil {
			continue
		}
		loaded[def.ID] = j
		if def.KeepRuns >= 1 {
			l.store.SetKeepRuns(def.ID, def.KeepRuns)
		}
	}
	l.mu.Lock()
	l.jobs = loaded
	l.mu.Unlock()
	return loaded
}
func buildLoadedJob(def Definition, fileMtime time.Time) (loadedJob, error) {
	cron, err := ParseCron(def.Cron)
	if err != nil {
		return loadedJob{}, err
	}
	loc, err := time.LoadLocation(def.Timezone)
	if err != nil {
		return loadedJob{}, err
	}
	return loadedJob{def: def, cron: cron, loc: loc, fileMtime: fileMtime}, nil
}
func (l *Loop) jobFileMissing(jobID string) bool {
	_, err := os.Stat(filepath.Join(l.dir, jobID+".toml"))
	return errors.Is(err, os.ErrNotExist)
}
func (l *Loop) getJob(id string) (loadedJob, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	j, ok := l.jobs[id]
	return j, ok
}
func (l *Loop) loadJobState(jobID string) (*JobState, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	st, roErr := l.store.Load()
	if roErr != nil {
		return nil, roErr
	}
	return cloneJobState(st.Jobs[jobID]), nil
}
func (l *Loop) mutateActiveRun(jobID string, keepRuns int, runID string, fn func(cur *JobState, ar *Run) bool) (*JobState, error) {
	return l.mutateJob(jobID, keepRuns, func(cur *JobState) bool {
		if cur.ActiveRun == nil || cur.ActiveRun.RunID != runID {
			return false
		}
		return fn(cur, cur.ActiveRun)
	})
}
func (l *Loop) mutateJob(jobID string, keepRuns int, fn func(js *JobState) bool) (*JobState, error) {
	l.mu.Lock()
	js, changed, err := mutateStoreJob(l.store, jobID, keepRuns, fn)
	l.mu.Unlock()
	if err == nil && changed {
		if js != nil && js.ActiveRun != nil {
			l.wake()
		}
		l.notifyChange(jobID, "state_changed")
	}
	return js, err
}
func mutateStoreJob(store *Store, jobID string, keepRuns int, fn func(js *JobState) bool) (*JobState, bool, error) {
	if keepRuns >= 1 {
		store.SetKeepRuns(jobID, keepRuns)
	}
	st, roErr := store.Load()
	if roErr != nil {
		return nil, false, roErr
	}
	js := st.Jobs[jobID]
	if js == nil {
		js = &JobState{}
		st.Jobs[jobID] = js
	}
	if !fn(js) {
		return cloneJobState(js), false, nil
	}
	if err := store.Save(st); err != nil {
		return nil, false, err
	}
	return cloneJobState(js), true, nil
}
func cloneJobState(js *JobState) *JobState {
	if js == nil {
		return &JobState{}
	}
	cp := *js
	if js.ActiveRun != nil {
		ar := *js.ActiveRun
		cp.ActiveRun = &ar
	}
	cp.Runs = append([]Run(nil), js.Runs...)
	return &cp
}

func mapTurnStatus(status string) (string, bool) {
	terminal := map[string]string{
		appwire.TurnStatusCompleted: StatusSucceeded, StatusSucceeded: StatusSucceeded,
		appwire.TurnStatusFailed: StatusFailed, appwire.TurnStatusInterrupted: StatusInterrupted,
	}
	s, ok := terminal[status]
	return s, ok
}
func refForRun(def Definition, js *JobState, run *Run) string {
	if run != nil && run.Ref != "" {
		return run.Ref
	}
	if def.Session != "" && def.Session != SessionSticky && def.Session != SessionFresh {
		return def.Session
	}
	if js != nil && js.TargetSession != "" {
		if def.Session != SessionFresh || run == nil || run.SessionID == "" || sessionIDFromRef(js.TargetSession) == run.SessionID {
			return js.TargetSession
		}
	}
	if run != nil && run.SessionID != "" {
		return normalizeRef("", run.SessionID)
	}
	return ""
}
func sessionIDFromRef(ref string) string {
	if parsed, err := appwire.ParseRef(ref); err == nil {
		return parsed.ThreadID
	}
	return ref
}
func normalizeRef(ref, sessionID string) string {
	if ref != "" {
		return ref
	}
	if sessionID == "" {
		return ""
	}
	if strings.Contains(sessionID, ":") {
		return sessionID
	}
	return appwire.LocalRef(sessionID).String()
}
func resolveDispatchTarget(sessionMode, targetSession string) (string, bool) {
	switch sessionMode {
	case SessionSticky:
		return targetSession, true
	case SessionFresh:
		return "", false
	}
	return sessionMode, false
}
func launchInputFor(job Definition, run Run) LaunchInput {
	return LaunchInput{
		JobID: job.ID, Model: job.Model, Effort: job.Effort, CWD: job.CWD,
		Input: job.Prompt, Sandbox: job.Sandbox, NonInteractive: true,
		ClientMutationID: dispatchMutationID(job.ID, run),
	}
}
func turnInputFor(job Definition, run Run, targetRef, instanceID string) TurnInput {
	return TurnInput{
		Ref: targetRef, ExpectedInstanceID: instanceID,
		ClientMutationID: dispatchMutationID(job.ID, run), Input: job.Prompt,
	}
}
func sameActiveTurn(run Run, target Target) bool {
	if run.TurnID == "" || target.ActiveTurnID != run.TurnID {
		return false
	}
	return run.InstanceID == "" || target.InstanceID == "" || target.InstanceID == run.InstanceID
}
func sha256Hex(format string, args ...any) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf(format, args...)))
	return hex.EncodeToString(sum[:])
}
func dispatchMutationID(jobID string, run Run) string {
	if run.Manual && run.RunID != "" {
		return sha256Hex("%s|manual|%s|%d", jobID, run.RunID, run.Attempt)
	}
	return ClientMutationID(jobID, run.Slot, run.Attempt)
}
func interruptMutationID(jobID, runID, kind string) string {
	return sha256Hex("%s|%s|%s", jobID, runID, kind)
}
func fileHashAndMtime(path string) (string, time.Time, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", time.Time{}, false
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", time.Time{}, false
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), info.ModTime().UTC(), true
}
func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b.UTC()
	}
	return a.UTC()
}
func jobSlotAnchor(createdAt, fileMtime time.Time, js *JobState, fallback time.Time) time.Time {
	anchor := maxTime(createdAt, fileMtime)
	if js != nil && !js.LastSlot.IsZero() {
		anchor = js.LastSlot
	}
	if anchor.IsZero() {
		return fallback
	}
	return anchor
}
func sortedKeys[V any](m map[string]V) []string {
	return slices.Sorted(maps.Keys(m))
}

// applyEnabledTransition clears pauses and rebases last_slot when enabling.
func applyEnabledTransition(wasEnabled, enabled, explicitEnable bool, now time.Time) func(*JobState) bool {
	return func(cur *JobState) bool {
		if enabled && (!wasEnabled || (explicitEnable && cur.PausedBy != "")) {
			cur.PausedBy, cur.FailStreak, cur.LastSlot = "", 0, now
			return true
		}
		if enabled || cur.PausedBy == PausedByUser {
			return false
		}
		cur.PausedBy = PausedByUser
		return true
	}
}
