package schedule

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/appwire"
)

// dispatchJob resolves the target and starts one turn. Scheduled failures are
// recorded as terminal runs; manual failures return the adapter error.
func (l *Loop) dispatchJob(ctx context.Context, def Definition, js *JobState, slot time.Time, manual bool, now time.Time) (Run, error) {
	targetRef, isSticky := resolveDispatchTarget(def.Session, js.TargetSession)
	instanceID := ""
	if targetRef != "" {
		readCtx, cancelRead := l.adapterCallContext(ctx)
		target, readErr := l.adapter.ReadTarget(readCtx, targetRef)
		cancelRead()
		if ctx.Err() != nil {
			return Run{}, ctx.Err()
		}
		switch {
		case errors.Is(readErr, ErrTargetMissing) || (readErr == nil && !target.Exists):
			if isSticky {
				targetRef = ""
			} else {
				return l.failDispatch(manual, def, slot, ErrTargetMissing, StatusInterrupted, ReasonTargetMissing, "", now)
			}
		case readErr != nil:
			return Run{}, readErr
		case target.ResumeRequired:
			return l.failDispatch(manual, def, slot,
				fmt.Errorf("%w: target session requires explicit user resume", ErrLaunchRejected),
				StatusFailed, "", ErrLaunchRejected.Error()+": target session requires explicit user resume", now)
		case target.Busy:
			return l.failDispatch(manual, def, slot, ErrTargetBusy, StatusSkipped, ReasonTargetBusy, "", now)
		default:
			instanceID = target.InstanceID
		}
	}
	run := Run{RunID: NewRunID(), Slot: slot, Manual: manual, Status: StatusRunning, Ref: targetRef}
	landed, err := l.dispatch(ctx, def, run, targetRef, instanceID)
	if err == nil {
		startedAt := l.adapter.Now().UTC().Truncate(time.Second)
		return l.adopt(def, run, landed, startedAt)
	}
	if ctx.Err() != nil {
		return Run{}, ctx.Err()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return Run{}, err
	}
	status, reason := StatusInterrupted, ""
	switch {
	case errors.Is(err, ErrTargetBusy):
		status, reason = StatusSkipped, ReasonTargetBusy
	case errors.Is(err, ErrTargetMissing):
		reason = ReasonTargetMissing
	case errors.Is(err, ErrLaunchRejected):
		status = StatusFailed
	}
	return l.failDispatch(manual, def, slot, err, status, reason, err.Error(), now)
}

func (l *Loop) failDispatch(manual bool, def Definition, slot time.Time, err error, status, reason, errText string, now time.Time) (Run, error) {
	if manual {
		return Run{}, err
	}
	return Run{}, l.recordOutcome(def, slot, status, reason, errText, now)
}

func (l *Loop) dispatch(ctx context.Context, def Definition, run Run, targetRef, instanceID string) (landedTurn, error) {
	mutID := manualMutationID(run.RunID)
	if !run.Manual {
		mutID = ClientMutationID(def.ID, run.Slot, def.Prompt)
	}
	if targetRef != "" {
		startCtx, cancelStart := l.adapterDispatchContext(ctx)
		res, err := l.adapter.StartTurn(startCtx, TurnInput{Ref: targetRef, ExpectedInstanceID: instanceID, ClientMutationID: mutID, Input: def.Prompt})
		cancelStart()
		if err == nil {
			return landedTurn{ref: targetRef, sessionID: cmp.Or(res.SessionID, sessionIDFromRef(targetRef)), instanceID: res.InstanceID, turnID: res.TurnID}, nil
		}
		if !errors.Is(err, ErrTargetMissing) || def.Session != SessionSticky {
			return landedTurn{}, err
		}
	}
	createCtx, cancelCreate := l.adapterDispatchContext(ctx)
	res, err := l.adapter.CreateSession(createCtx, LaunchInput{
		JobID: def.ID, Model: def.Model, Effort: def.Effort, CWD: def.CWD,
		Input: def.Prompt, Sandbox: def.Sandbox, NonInteractive: true, ClientMutationID: mutID,
	})
	cancelCreate()
	if err != nil {
		return landedTurn{}, err
	}
	return landedTurn{ref: normalizeRef(res.Ref, res.SessionID), sessionID: cmp.Or(res.SessionID, sessionIDFromRef(res.Ref)), instanceID: res.InstanceID, turnID: res.TurnID}, nil
}

type landedTurn struct{ ref, sessionID, instanceID, turnID string }

func (l *Loop) adopt(def Definition, run Run, res landedTurn, now time.Time) (Run, error) {
	run.Ref, run.SessionID = res.ref, cmp.Or(res.sessionID, sessionIDFromRef(res.ref))
	run.InstanceID, run.TurnID, run.StartedAt = res.instanceID, strings.TrimSpace(res.turnID), now
	adopted, changed := run, false
	_, err := l.mutateJob(def.ID, def.KeepRuns, func(cur *JobState) bool {
		if cur.ActiveRun != nil {
			return false
		}
		cp := run
		cur.ActiveRun = &cp
		if !run.Manual {
			cur.LastSlot = run.Slot
		}
		if def.Session == SessionSticky && run.Ref != "" {
			cur.TargetSession = run.Ref
		}
		changed = true
		return true
	})
	if err != nil {
		return Run{}, err
	}
	if !changed {
		return Run{}, ErrActiveRun
	}
	return adopted, nil
}

func (l *Loop) settleRunning(ctx context.Context, job loadedJob, js *JobState, now time.Time) (*JobState, error) {
	run := *js.ActiveRun
	ref := refForRun(job.def, js, &run)
	pollCtx, cancelPoll := l.adapterCallContext(ctx)
	rs, pollErr := l.adapter.PollTurn(pollCtx, ref, run.SessionID, run.TurnID)
	cancelPoll()
	if ctx.Err() != nil {
		return js, ctx.Err()
	}
	switch {
	case errors.Is(pollErr, ErrTargetMissing):
		return l.finishRun(job.def, run.RunID, StatusInterrupted, ReasonTargetMissing, "", now)
	case pollErr == nil:
		if terminal, ok := mapTurnStatus(rs.Status); ok {
			return l.finishRun(job.def, run.RunID, terminal, "", rs.Error, now)
		}
		if rs.DaemonDead {
			return l.finishRun(job.def, run.RunID, StatusInterrupted, "", rs.Error, now)
		}
	}
	if run.StartedAt.IsZero() || now.Sub(run.StartedAt) < job.def.MaxRun {
		return js, nil
	}
	readCtx, cancelRead := l.adapterCallContext(ctx)
	target, readErr := l.adapter.ReadTarget(readCtx, ref)
	cancelRead()
	if ctx.Err() != nil {
		return js, ctx.Err()
	}
	if errors.Is(readErr, ErrTargetMissing) || (readErr == nil && !target.Exists) {
		return l.finishRun(job.def, run.RunID, StatusInterrupted, ReasonTargetMissing, "", now)
	}
	if readErr != nil || !sameActiveTurn(run, target) {
		return js, nil //nolint:nilerr // unverifiable target; retry on the next tick
	}
	intCtx, cancelInt := l.adapterCallContext(ctx)
	intErr := l.adapter.Interrupt(intCtx, ref, cmp.Or(run.InstanceID, target.InstanceID), job.def.ID+"|"+run.RunID+"|max_run")
	cancelInt()
	switch {
	case ctx.Err() != nil:
		return js, ctx.Err()
	case intErr == nil:
		return l.finishRun(job.def, run.RunID, StatusInterrupted, "", "", now)
	case errors.Is(intErr, ErrTargetMissing):
		return l.finishRun(job.def, run.RunID, StatusInterrupted, ReasonTargetMissing, "", now)
	}
	return js, nil
}

// recordOutcome appends a terminal run and advances last_slot past slot.
func (l *Loop) recordOutcome(def Definition, slot time.Time, status, reason, errText string, now time.Time) error {
	run := Run{RunID: NewRunID(), Slot: slot, Status: status, Reason: reason, EndedAt: now, Error: errText}
	_, err := l.mutateJob(def.ID, def.KeepRuns, func(cur *JobState) bool {
		cur.Runs = append([]Run{run}, cur.Runs...)
		cur.LastSlot = slot
		applyRunOutcomeStreak(cur, status, def.Enabled)
		return true
	})
	return err
}

func (l *Loop) finishRun(def Definition, runID, status, reason, errText string, now time.Time) (*JobState, error) {
	return l.mutateJob(def.ID, def.KeepRuns, func(cur *JobState) bool {
		if cur.ActiveRun == nil || cur.ActiveRun.RunID != runID {
			return false
		}
		done := *cur.ActiveRun
		done.Status, done.Reason, done.Error, done.EndedAt = status, reason, errText, now
		cur.Runs = append([]Run{done}, cur.Runs...)
		cur.ActiveRun = nil
		applyRunOutcomeStreak(cur, status, def.Enabled)
		return true
	})
}

func applyRunOutcomeStreak(cur *JobState, status string, enabled bool) {
	switch status {
	case StatusSucceeded:
		cur.FailStreak = 0
	case StatusFailed, StatusInterrupted:
		cur.FailStreak++
		if enabled && cur.FailStreak >= failStreakLimit && cur.PausedBy == "" {
			cur.PausedBy = PausedByFailStreak
		}
	}
}

func mapTurnStatus(status string) (string, bool) {
	switch status {
	case appwire.TurnStatusCompleted, StatusSucceeded:
		return StatusSucceeded, true
	case appwire.TurnStatusFailed:
		return StatusFailed, true
	case appwire.TurnStatusInterrupted:
		return StatusInterrupted, true
	default:
		return "", false
	}
}

func refForRun(def Definition, js *JobState, run *Run) string {
	if run != nil && run.Ref != "" {
		return run.Ref
	}
	if def.Session != "" && def.Session != SessionSticky && def.Session != SessionFresh {
		return def.Session
	}
	if js != nil && js.TargetSession != "" {
		return js.TargetSession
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
	if sessionID == "" || strings.Contains(sessionID, ":") {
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

func sameActiveTurn(run Run, target Target) bool {
	if run.TurnID == "" || (run.InstanceID != "" && target.InstanceID != "" && target.InstanceID != run.InstanceID) {
		return false
	}
	return target.ActiveTurnID == run.TurnID || (target.ActiveTurnID == "" && slices.Contains(target.PendingTurnIDs, run.TurnID))
}
