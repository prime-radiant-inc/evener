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

// dispatchJob resolves the target and starts one turn. Scheduled fires retry
// transient target blocks inside grace and always record an outcome notice;
// manual runs keep their immediate refusal behavior and return the adapter
// error.
func (l *Loop) dispatchJob(ctx context.Context, def Definition, js *JobState, slot time.Time, manual bool, now time.Time) (Run, error) {
	if manual {
		return l.dispatchManual(ctx, def, js, slot)
	}
	return l.dispatchScheduled(ctx, def, js, slot, now)
}

func (l *Loop) dispatchManual(ctx context.Context, def Definition, js *JobState, slot time.Time) (Run, error) {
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
				return Run{}, ErrTargetMissing
			}
		case readErr != nil:
			return Run{}, readErr
		case target.ResumeRequired:
			return Run{}, fmt.Errorf("%w: target session requires explicit user resume", ErrLaunchRejected)
		case target.Busy:
			return Run{}, ErrTargetBusy
		default:
			instanceID = target.InstanceID
		}
	}
	run := Run{RunID: NewRunID(), Slot: slot, Manual: true, Status: StatusRunning, Ref: targetRef}
	landed, err := l.dispatch(ctx, def, run, targetRef, instanceID)
	if err == nil {
		startedAt := l.adapter.Now().UTC().Truncate(time.Second)
		return l.adopt(def, run, landed, startedAt, nil)
	}
	return Run{}, err
}

func (l *Loop) dispatchScheduled(ctx context.Context, def Definition, js *JobState, slot time.Time, now time.Time) (Run, error) {
	pending := clonePending(js.Pending)
	runID := NewRunID()
	if pending != nil && pending.Slot.Equal(slot) {
		runID = pending.RunID
	} else {
		pending = nil
	}
	queuedBehindAsk := pending != nil && pending.Reason == ReasonQueuedBehindAsk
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
				return Run{}, l.recordTerminalOutcome(def, pending, slot, StatusInterrupted, ReasonTargetMissing, "", now)
			}
		case readErr != nil:
			reason := ReasonTargetUnavailable
			if queuedBehindAsk {
				reason = ReasonQueuedBehindAsk
			}
			_, err := l.persistPending(def, runID, slot, reason, readErr.Error(), "", false, nil, now)
			return Run{}, err
		case target.ResumeRequired:
			return Run{}, l.recordTerminalOutcome(def, pending, slot, StatusFailed, ReasonResumeRequired, "target session requires explicit user resume", now)
		case target.AwaitingHuman:
			notice := Notice{Kind: NoticeKindQueuedBehindAsk, Slot: slot, RunID: runID, Ref: targetRef, Reason: ReasonQueuedBehindAsk}
			_, err := l.persistPending(def, runID, slot, ReasonQueuedBehindAsk, "", "", false, &notice, now)
			return Run{}, err
		case target.AwaitingApproval:
			reason := ReasonTargetBusy
			if queuedBehindAsk {
				reason = ReasonQueuedBehindAsk
			}
			_, err := l.persistPending(def, runID, slot, reason, "", "", false, nil, now)
			return Run{}, err
		case target.QueuedInput || target.WaitingInput:
			// Queued messages and unincorporated pending input (for example a
			// steer) drain as user turns. Interrupting would park them behind
			// the interrupt fence and keep RequireIdle start refused, so wait
			// inside grace instead.
			reason := ReasonTargetBusy
			if queuedBehindAsk {
				reason = ReasonQueuedBehindAsk
			}
			_, err := l.persistPending(def, runID, slot, reason, "", "", false, nil, now)
			return Run{}, err
		case queuedBehindAsk && (target.ActiveTurn || strings.TrimSpace(target.ActiveTurnID) != "" || target.Busy):
			// The human may have answered the ask while the daemon is still
			// processing that answer. Remain queued until the target is idle
			// instead of interrupting the answer turn.
			_, err := l.persistPending(def, runID, slot, ReasonQueuedBehindAsk, "", "", false, nil, now)
			return Run{}, err
		case target.ActiveTurn || strings.TrimSpace(target.ActiveTurnID) != "":
			if pending != nil && pending.StartOutcomeUnknown {
				launched, done, replace, err := l.retryPendingStartBeforeInterrupt(ctx, def, pending, runID, slot, targetRef, target, isSticky, now)
				if err != nil || done {
					return launched, err
				}
				if replace {
					targetRef, instanceID = "", ""
					break
				}
			}
			instanceID = target.InstanceID
			var (
				result scheduledInterruptResult
				err    error
			)
			pending, result, err = l.interruptForScheduled(ctx, def, pending, runID, slot, targetRef, target, isSticky, now)
			if err != nil {
				return Run{}, err
			}
			switch result {
			case scheduledInterruptFinalized:
				return Run{}, nil
			case scheduledInterruptReplace:
				targetRef, instanceID = "", ""
			}
		case target.Busy:
			reason := ReasonTargetBusy
			if queuedBehindAsk {
				reason = ReasonQueuedBehindAsk
			}
			_, err := l.persistPending(def, runID, slot, reason, "", "", false, nil, now)
			return Run{}, err
		default:
			instanceID = target.InstanceID
		}
	}
	run := Run{RunID: runID, Slot: slot, Status: StatusRunning, Ref: targetRef}
	delivered := Notice{Kind: NoticeKindDelivered, Slot: slot, RunID: runID, Reason: pendingDeliveryReason(pending)}
	landed, err := l.dispatch(ctx, def, run, targetRef, instanceID)
	if err == nil {
		startedAt := l.adapter.Now().UTC().Truncate(time.Second)
		return l.adopt(def, run, landed, startedAt, &delivered)
	}
	if ctx.Err() != nil {
		return Run{}, ctx.Err()
	}
	switch {
	case errors.Is(err, ErrTargetBusy):
		reason := ReasonTargetBusy
		if pending != nil && pending.Reason == ReasonQueuedBehindAsk {
			reason = ReasonQueuedBehindAsk
		} else if pending != nil && pending.InterruptedTurnID != "" {
			reason = ReasonInterruptPending
		}
		_, persistErr := l.persistPending(def, runID, slot, reason, err.Error(), "", false, nil, now)
		return Run{}, persistErr
	case errors.Is(err, ErrTargetMissing):
		return Run{}, l.recordTerminalOutcome(def, pending, slot, StatusInterrupted, ReasonTargetMissing, err.Error(), now)
	case errors.Is(err, ErrLaunchRejected):
		return Run{}, l.recordTerminalOutcome(def, pending, slot, StatusFailed, "", err.Error(), now)
	default:
		reason := ReasonTargetBusy
		if pending != nil && pending.Reason == ReasonQueuedBehindAsk {
			reason = ReasonQueuedBehindAsk
		}
		_, persistErr := l.persistPending(def, runID, slot, reason, err.Error(), "", true, nil, now)
		return Run{}, persistErr
	}
}

// retryPendingStartBeforeInterrupt replays a scheduled RequireIdle start whose
// previous response was lost so an already-accepted own turn is adopted instead
// of being interrupted. It continues to the interrupt path only when the peer
// definitively reports the target busy.
func (l *Loop) retryPendingStartBeforeInterrupt(ctx context.Context, def Definition, pending *PendingAttempt, runID string, slot time.Time, targetRef string, target Target, isSticky bool, now time.Time) (Run, bool, bool, error) {
	startCtx, cancelStart := l.adapterDispatchContext(ctx)
	res, err := l.adapter.StartTurn(startCtx, TurnInput{
		Ref: targetRef, ExpectedInstanceID: target.InstanceID,
		ClientMutationID: ClientMutationID(def.ID, slot, def.Prompt), Input: def.Prompt,
	})
	cancelStart()
	if ctx.Err() != nil {
		return Run{}, true, false, ctx.Err()
	}
	switch {
	case err == nil:
		run := Run{RunID: runID, Slot: slot, Status: StatusRunning, Ref: targetRef}
		landed := landedTurn{
			ref: targetRef, sessionID: cmp.Or(res.SessionID, sessionIDFromRef(targetRef)),
			instanceID: cmp.Or(res.InstanceID, target.InstanceID), turnID: res.TurnID,
		}
		delivered := Notice{Kind: NoticeKindDelivered, Slot: slot, RunID: runID, Reason: pendingDeliveryReason(pending)}
		startedAt := l.adapter.Now().UTC().Truncate(time.Second)
		adopted, err := l.adopt(def, run, landed, startedAt, &delivered)
		return adopted, true, false, err
	case errors.Is(err, ErrTargetBusy):
		return Run{}, false, false, nil
	case errors.Is(err, ErrTargetMissing):
		if isSticky {
			return Run{}, false, true, nil
		}
		return Run{}, true, false, l.recordTerminalOutcome(def, pending, slot, StatusInterrupted, ReasonTargetMissing, err.Error(), now)
	case errors.Is(err, ErrLaunchRejected):
		return Run{}, true, false, l.recordTerminalOutcome(def, pending, slot, StatusFailed, "", err.Error(), now)
	default:
		reason := ReasonTargetBusy
		if pending.InterruptedTurnID != "" {
			reason = ReasonInterruptPending
		}
		_, persistErr := l.persistPending(def, runID, slot, reason, err.Error(), pending.InterruptedTurnID, true, nil, now)
		return Run{}, true, false, persistErr
	}
}

type scheduledInterruptResult int

const (
	scheduledInterruptContinue scheduledInterruptResult = iota
	scheduledInterruptFinalized
	scheduledInterruptReplace
)

func (l *Loop) interruptForScheduled(ctx context.Context, def Definition, pending *PendingAttempt, runID string, slot time.Time, targetRef string, target Target, isSticky bool, now time.Time) (*PendingAttempt, scheduledInterruptResult, error) {
	turnID := strings.TrimSpace(target.ActiveTurnID)
	if pending != nil && turnID != "" && pending.InterruptedTurnID == turnID {
		return pending, scheduledInterruptContinue, nil
	}
	intCtx, cancelInt := l.adapterCallContext(ctx)
	intErr := l.adapter.Interrupt(intCtx, targetRef, target.InstanceID, InterruptMutationID(def.ID, slot, cmp.Or(turnID, "active")))
	cancelInt()
	if ctx.Err() != nil {
		return pending, scheduledInterruptContinue, ctx.Err()
	}
	switch {
	case errors.Is(intErr, ErrTargetMissing):
		if isSticky {
			return pending, scheduledInterruptReplace, nil
		}
		return pending, scheduledInterruptFinalized, l.recordTerminalOutcome(def, pending, slot, StatusInterrupted, ReasonTargetMissing, intErr.Error(), now)
	case errors.Is(intErr, ErrLaunchRejected):
		return pending, scheduledInterruptFinalized, l.recordTerminalOutcome(def, pending, slot, StatusFailed, "", intErr.Error(), now)
	case intErr != nil:
		updated, err := l.persistPending(def, runID, slot, ReasonInterruptPending, intErr.Error(), "", false, nil, now)
		return updated, scheduledInterruptContinue, err
	}
	notice := Notice{Kind: NoticeKindInterruptedActiveTurn, Slot: slot, RunID: runID, Ref: targetRef, TurnID: turnID}
	updated, err := l.persistPending(def, runID, slot, ReasonInterruptPending, "", turnID, false, &notice, now)
	return updated, scheduledInterruptContinue, err
}

func pendingDeliveryReason(pending *PendingAttempt) string {
	if pending == nil {
		return ""
	}
	if pending.InterruptedTurnID != "" {
		return NoticeKindInterruptedActiveTurn
	}
	if pending.Reason == ReasonQueuedBehindAsk {
		return ReasonQueuedBehindAsk
	}
	return ""
}

func (l *Loop) persistPending(def Definition, runID string, slot time.Time, reason, errText, interruptedTurnID string, startOutcomeUnknown bool, notice *Notice, now time.Time) (*PendingAttempt, error) {
	updated := PendingAttempt{
		RunID:               runID,
		Slot:                slot,
		Reason:              reason,
		StartedAt:           now,
		InterruptedTurnID:   interruptedTurnID,
		Error:               errText,
		StartOutcomeUnknown: startOutcomeUnknown,
	}
	var result PendingAttempt
	_, err := l.mutateJob(def.ID, def.KeepRuns, func(cur *JobState) bool {
		changed := false
		if cur.Pending == nil || !cur.Pending.Slot.Equal(slot) || cur.Pending.RunID != runID {
			cur.Pending = &updated
			changed = true
		} else {
			p := cur.Pending
			if p.Reason != updated.Reason {
				p.Reason = updated.Reason
				changed = true
			}
			if p.StartedAt.IsZero() {
				p.StartedAt = updated.StartedAt
				changed = true
			}
			if updated.InterruptedTurnID != "" && p.InterruptedTurnID != updated.InterruptedTurnID {
				p.InterruptedTurnID = updated.InterruptedTurnID
				changed = true
			}
			if p.Error != updated.Error {
				p.Error = updated.Error
				changed = true
			}
			if p.StartOutcomeUnknown != updated.StartOutcomeUnknown {
				p.StartOutcomeUnknown = updated.StartOutcomeUnknown
				changed = true
			}
		}
		if notice != nil {
			changed = addNotice(cur, *notice) || changed
		}
		result = *cur.Pending
		return changed
	})
	if err != nil {
		return nil, err
	}
	return &result, nil
}

// recordTerminalOutcome is the single terminal writer for a scheduled slot:
// it appends the terminal run, advances last_slot, clears pending, emits one
// blocked notice, and updates the failure streak in one state mutation.
func (l *Loop) recordTerminalOutcome(def Definition, pending *PendingAttempt, slot time.Time, status, reason, errText string, now time.Time) error {
	runID := ""
	noticeReason := reason
	if pending != nil {
		runID = pending.RunID
		if reason == ReasonGraceExpired && pending.Reason != "" {
			noticeReason = pending.Reason
		}
	}
	if runID == "" {
		runID = NewRunID()
	}
	run := Run{RunID: runID, Slot: slot, Status: status, Reason: reason, EndedAt: now, Error: errText}
	notice := Notice{Kind: NoticeKindBlocked, Slot: slot, At: now, Reason: noticeReason, RunID: runID, Error: errText}
	_, err := l.mutateJob(def.ID, def.KeepRuns, func(cur *JobState) bool {
		if pending != nil {
			cur.Pending = nil
		}
		cur.Runs = append([]Run{run}, cur.Runs...)
		advanceLastSlot(cur, slot)
		addNotice(cur, notice)
		applyRunOutcomeStreak(cur, status, def.Enabled)
		return true
	})
	return err
}

func clonePending(p *PendingAttempt) *PendingAttempt {
	if p == nil {
		return nil
	}
	cp := *p
	return &cp
}

func addNotice(cur *JobState, notice Notice) bool {
	for _, existing := range cur.Notices {
		if existing.Kind == notice.Kind && existing.Slot.Equal(notice.Slot) {
			return false
		}
	}
	cur.Notices = append([]Notice{notice}, cur.Notices...)
	return true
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

func (l *Loop) adopt(def Definition, run Run, res landedTurn, now time.Time, notice *Notice) (Run, error) {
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
			advanceLastSlot(cur, run.Slot)
		}
		if def.Session == SessionSticky && run.Ref != "" {
			cur.TargetSession = run.Ref
		}
		if notice != nil {
			cur.Pending = nil
			delivered := *notice
			delivered.At = now
			delivered.Ref = run.Ref
			delivered.TurnID = run.TurnID
			delivered.Error = ""
			addNotice(cur, delivered)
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

func advanceLastSlot(cur *JobState, slot time.Time) {
	if cur.LastSlot.Before(slot) {
		cur.LastSlot = slot
	}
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
