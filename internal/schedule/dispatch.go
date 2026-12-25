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
	landed, err := l.dispatch(ctx, def, run, targetRef, instanceID, "")
	if err == nil {
		startedAt := l.adapter.Now().UTC().Truncate(time.Second)
		return l.adopt(def, run, landed, startedAt, nil, true)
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
	retryingPending := pending != nil
	queuedBehindAsk := pending != nil && pending.Reason == ReasonQueuedBehindAsk
	targetRef, isSticky := resolveDispatchTarget(def.Session, js.TargetSession)
	if pending != nil && pending.Ref != "" {
		targetRef = pending.Ref
	}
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
			_, err := l.persistPending(def, runID, slot, reason, readErr.Error(), "", targetRef, nil, now)
			return Run{}, err
		case target.ResumeRequired:
			return Run{}, l.recordTerminalOutcome(def, pending, slot, StatusFailed, ReasonResumeRequired, "target session requires explicit user resume", now)
		case target.AwaitingHuman:
			var notice *Notice
			if !queuedBehindAsk {
				notice = &Notice{Kind: NoticeKindQueuedBehindAsk, Slot: slot, RunID: runID, Ref: targetRef, Reason: ReasonQueuedBehindAsk}
			}
			_, err := l.persistPending(def, runID, slot, ReasonQueuedBehindAsk, "", "", targetRef, notice, now)
			return Run{}, err
		case target.ActiveTurn && !queuedBehindAsk:
			instanceID = target.InstanceID
			if pending != nil {
				// A pending attempt may already have been accepted by a peer
				// that lost the response. Check the durable mutation journal
				// before interrupting so an accepted start is adopted and no
				// busy request is submitted against a pre-upgrade daemon that
				// would journal a durable rejection under this ID.
				accepted, found, lookupErr := l.lookupAcceptedStart(ctx, targetRef, pendingStartMutationIDs(def, slot, pending))
				if ctx.Err() != nil {
					return Run{}, ctx.Err()
				}
				if lookupErr != nil {
					if errors.Is(lookupErr, ErrTargetMissing) {
						if isSticky {
							targetRef, instanceID = "", ""
							break
						}
						return Run{}, l.recordTerminalOutcome(def, pending, slot, StatusInterrupted, ReasonTargetMissing, lookupErr.Error(), now)
					}
					_, err := l.persistPending(def, runID, slot, ReasonTargetUnavailable, lookupErr.Error(), "", targetRef, nil, now)
					return Run{}, err
				}
				if found {
					return l.adoptAcceptedPending(def, pending, slot, targetRef, target.InstanceID, accepted)
				}
			}
			var (
				result scheduledInterruptResult
				err    error
			)
			pending, result, err = l.interruptForScheduled(ctx, def, pending, runID, slot, targetRef, target, isSticky, now)
			if err != nil {
				return Run{}, err
			}
			switch result {
			case scheduledInterruptFinalized, scheduledInterruptWait:
				return Run{}, nil
			case scheduledInterruptReplace:
				targetRef, instanceID = "", ""
			}
		case target.Busy || target.ActiveTurn:
			// Waiting ask answers, approval decisions, queued or claimed input,
			// steering, unincorporated starts/notes, and any other busy state
			// share this one grace-bounded wait path.
			reason := ReasonTargetBusy
			if queuedBehindAsk {
				reason = ReasonQueuedBehindAsk
			}
			_, err := l.persistPending(def, runID, slot, reason, "", "", targetRef, nil, now)
			return Run{}, err
		default:
			instanceID = target.InstanceID
		}
	}
	// Persist the resolved dispatch target before StartTurn so a retry after a
	// lost response adopts the turn against the session it was sent to, even
	// if the job's target changes before the next tick.
	pendingReason, pendingError, interruptedTurnID := "", "", ""
	if pending != nil {
		pendingReason, pendingError, interruptedTurnID = pending.Reason, pending.Error, pending.InterruptedTurnID
	}
	startMutationID := scheduledStartMutationID(def, slot, pending)
	updatedPending, err := l.persistPendingAttempt(def, runID, slot, pendingReason, pendingError, interruptedTurnID, targetRef, startMutationID, nil, now)
	if err != nil {
		return Run{}, err
	}
	pending = updatedPending
	run := Run{RunID: runID, Slot: slot, Status: StatusRunning, Ref: targetRef}
	delivered := Notice{Kind: NoticeKindDelivered, Slot: slot, RunID: runID, Reason: pendingDeliveryReason(pending)}
	landed, err := l.dispatch(ctx, def, run, targetRef, instanceID, startMutationID)
	if err == nil {
		startedAt := l.adapter.Now().UTC().Truncate(time.Second)
		updateStickyTarget := !retryingPending || landed.ref != pending.Ref
		return l.adopt(def, run, landed, startedAt, &delivered, updateStickyTarget)
	}
	if ctx.Err() != nil {
		return Run{}, ctx.Err()
	}
	return Run{}, l.settleDispatchFailure(def, pending, runID, slot, targetRef, err, now)
}

func (l *Loop) settleDispatchFailure(def Definition, pending *PendingAttempt, runID string, slot time.Time, targetRef string, err error, now time.Time) error {
	reason := ReasonTargetBusy
	if pending != nil && pending.Reason == ReasonQueuedBehindAsk {
		reason = ReasonQueuedBehindAsk
	} else if pending != nil && pending.InterruptedTurnID != "" {
		reason = ReasonInterruptPending
	}
	switch {
	case errors.Is(err, ErrTargetBusy):
		_, persistErr := l.persistPending(def, runID, slot, reason, err.Error(), "", targetRef, nil, now)
		return persistErr
	case errors.Is(err, ErrTargetMissing):
		return l.recordTerminalOutcome(def, pending, slot, StatusInterrupted, ReasonTargetMissing, err.Error(), now)
	case errors.Is(err, ErrLaunchRejected):
		return l.recordTerminalOutcome(def, pending, slot, StatusFailed, "", err.Error(), now)
	default:
		_, persistErr := l.persistPending(def, runID, slot, reason, err.Error(), "", targetRef, nil, now)
		return persistErr
	}
}

func pendingStartMutationIDs(def Definition, slot time.Time, pending *PendingAttempt) []string {
	var ids []string
	if pending != nil && pending.InterruptedTurnID != "" {
		ids = append(ids, RetryClientMutationID(def.ID, slot, def.Prompt, pending.InterruptedTurnID))
	}
	if pending != nil && pending.StartMutationID != "" && !slices.Contains(ids, pending.StartMutationID) {
		ids = append(ids, pending.StartMutationID)
	}
	if baseID := ClientMutationID(def.ID, slot, def.Prompt); !slices.Contains(ids, baseID) {
		ids = append(ids, baseID)
	}
	return ids
}

func scheduledStartMutationID(def Definition, slot time.Time, pending *PendingAttempt) string {
	if pending != nil && pending.InterruptedTurnID != "" {
		return RetryClientMutationID(def.ID, slot, def.Prompt, pending.InterruptedTurnID)
	}
	if pending != nil && pending.StartMutationID != "" {
		return pending.StartMutationID
	}
	return ClientMutationID(def.ID, slot, def.Prompt)
}

func (l *Loop) lookupAcceptedStart(ctx context.Context, ref string, mutationIDs []string) (TurnResult, bool, error) {
	if ref == "" || len(mutationIDs) == 0 {
		return TurnResult{}, false, nil
	}
	lookupCtx, cancelLookup := l.adapterCallContext(ctx)
	defer cancelLookup()
	return l.adapter.LookupAcceptedStart(lookupCtx, ref, mutationIDs)
}

func (l *Loop) adoptAcceptedPending(def Definition, pending *PendingAttempt, slot time.Time, targetRef, instanceID string, accepted TurnResult) (Run, error) {
	run := Run{RunID: pending.RunID, Slot: slot, Status: StatusRunning, Ref: targetRef}
	landed := landedTurn{
		ref: targetRef, sessionID: cmp.Or(accepted.SessionID, pending.SessionID, sessionIDFromRef(targetRef)),
		instanceID: cmp.Or(accepted.InstanceID, instanceID), turnID: accepted.TurnID,
	}
	delivered := Notice{Kind: NoticeKindDelivered, Slot: slot, RunID: pending.RunID, Reason: pendingDeliveryReason(pending)}
	startedAt := l.adapter.Now().UTC().Truncate(time.Second)
	return l.adopt(def, run, landed, startedAt, &delivered, false)
}

func (l *Loop) supersedePendingJob(ctx context.Context, def Definition, js *JobState, now time.Time) (*JobState, error) {
	pending := js.Pending
	if pending == nil {
		return js, nil
	}
	if pending.StartMutationID != "" && pending.Ref != "" {
		accepted, found, lookupErr := l.lookupAcceptedStart(ctx, pending.Ref, []string{pending.StartMutationID})
		if ctx.Err() != nil {
			return js, ctx.Err()
		}
		switch {
		case lookupErr != nil && !errors.Is(lookupErr, ErrTargetMissing):
			if now.Sub(pending.Slot) > def.Grace {
				unresolved := *pending
				unresolved.Reason = ReasonTargetUnavailable
				if err := l.recordTerminalOutcome(def, &unresolved, pending.Slot, StatusMissed, ReasonGraceExpired, lookupErr.Error(), now); err != nil {
					return js, err
				}
				return l.loadJobState(def.ID)
			}
			_, err := l.persistPending(def, pending.RunID, pending.Slot, ReasonTargetUnavailable, lookupErr.Error(), pending.InterruptedTurnID, pending.Ref, nil, now)
			return js, err
		case lookupErr == nil && found:
			if _, err := l.adoptAcceptedPending(def, pending, pending.Slot, pending.Ref, "", accepted); err != nil {
				return js, err
			}
			return l.loadJobState(def.ID)
		}
	}
	return l.cancelPendingJob(def, now, ReasonSuperseded)
}

type scheduledInterruptResult int

const (
	scheduledInterruptContinue scheduledInterruptResult = iota
	scheduledInterruptFinalized
	scheduledInterruptReplace
	scheduledInterruptWait
)

func (l *Loop) interruptForScheduled(ctx context.Context, def Definition, pending *PendingAttempt, runID string, slot time.Time, targetRef string, target Target, isSticky bool, now time.Time) (*PendingAttempt, scheduledInterruptResult, error) {
	turnID := strings.TrimSpace(target.ActiveTurnID)
	if pending != nil && turnID != "" && pending.InterruptedTurnID == turnID {
		return pending, scheduledInterruptContinue, nil
	}
	readCtx, cancelRead := l.adapterCallContext(ctx)
	current, readErr := l.adapter.ReadTarget(readCtx, targetRef)
	cancelRead()
	if ctx.Err() != nil {
		return pending, scheduledInterruptContinue, ctx.Err()
	}
	switch {
	case errors.Is(readErr, ErrTargetMissing) || (readErr == nil && !current.Exists):
		if isSticky {
			return pending, scheduledInterruptReplace, nil
		}
		return pending, scheduledInterruptFinalized, l.recordTerminalOutcome(def, pending, slot, StatusInterrupted, ReasonTargetMissing, "", now)
	case readErr != nil:
		updated, err := l.persistPending(def, runID, slot, ReasonTargetUnavailable, readErr.Error(), "", targetRef, nil, now)
		return updated, scheduledInterruptWait, err
	case !current.ActiveTurn || strings.TrimSpace(current.ActiveTurnID) != turnID:
		// The target changed after the dispatch read; do not interrupt a turn
		// the scheduler never classified as interruptible.
		updated, err := l.persistPending(def, runID, slot, ReasonTargetBusy, "", "", targetRef, nil, now)
		return updated, scheduledInterruptWait, err
	case current.InstanceID != "":
		target.InstanceID = current.InstanceID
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
		updated, err := l.persistPending(def, runID, slot, ReasonInterruptPending, intErr.Error(), "", targetRef, nil, now)
		return updated, scheduledInterruptContinue, err
	}
	notice := Notice{Kind: NoticeKindInterruptedActiveTurn, Slot: slot, RunID: runID, Ref: targetRef, TurnID: turnID}
	updated, err := l.persistPending(def, runID, slot, ReasonInterruptPending, "", turnID, targetRef, &notice, now)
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

func (l *Loop) persistPending(def Definition, runID string, slot time.Time, reason, errText, interruptedTurnID, ref string, notice *Notice, now time.Time) (*PendingAttempt, error) {
	return l.persistPendingAttempt(def, runID, slot, reason, errText, interruptedTurnID, ref, "", notice, now)
}

func (l *Loop) persistPendingAttempt(def Definition, runID string, slot time.Time, reason, errText, interruptedTurnID, ref, startMutationID string, notice *Notice, now time.Time) (*PendingAttempt, error) {
	updated := PendingAttempt{
		RunID:             runID,
		Slot:              slot,
		Reason:            reason,
		StartedAt:         now,
		InterruptedTurnID: interruptedTurnID,
		Ref:               ref,
		SessionID:         sessionIDFromRef(ref),
		StartMutationID:   startMutationID,
		Error:             errText,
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
			if p.Ref != updated.Ref {
				p.Ref = updated.Ref
				changed = true
			}
			if p.SessionID != updated.SessionID {
				p.SessionID = updated.SessionID
				changed = true
			}
			if updated.StartMutationID != "" && p.StartMutationID != updated.StartMutationID {
				p.StartMutationID = updated.StartMutationID
				changed = true
			}
			if p.Error != updated.Error {
				p.Error = updated.Error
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

func (l *Loop) dispatch(ctx context.Context, def Definition, run Run, targetRef, instanceID, mutationID string) (landedTurn, error) {
	mutID := manualMutationID(run.RunID)
	if !run.Manual {
		mutID = mutationID
		if mutID == "" {
			mutID = ClientMutationID(def.ID, run.Slot, def.Prompt)
		}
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

func (l *Loop) adopt(def Definition, run Run, res landedTurn, now time.Time, notice *Notice, updateStickyTarget bool) (Run, error) {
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
		if updateStickyTarget && def.Session == SessionSticky && run.Ref != "" {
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
