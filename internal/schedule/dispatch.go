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
		target, readErr := l.readDispatchTarget(ctx, def, targetRef)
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
	runID := NewRunID()
	pending := PendingAttempt{RunID: runID, Slot: slot, Manual: true, Project: def.Project,
		Ref: targetRef, InstanceID: instanceID, StartMutationID: manualMutationID(runID)}
	return l.dispatch(ctx, def, pending, true)
}

func (l *Loop) readDispatchTarget(ctx context.Context, def Definition, ref string) (Target, error) {
	if err := l.checkTarget(ctx, def, ref); err != nil {
		return Target{}, err
	}
	readCtx, cancel := l.adapterCallContext(ctx)
	defer cancel()
	return l.adapter.ReadTarget(readCtx, ref, def.Project != nil)
}

func (l *Loop) dispatchScheduled(ctx context.Context, def Definition, js *JobState, slot time.Time, now time.Time) (Run, error) {
	pending := clonePending(js.Pending)
	runID := NewRunID()
	if pending != nil && pending.Slot.Equal(slot) {
		runID = pending.RunID
		def.Project = cmp.Or(pending.Project, def.Project)
	} else {
		pending = nil
	}
	retryingPending := pending != nil
	queuedBehindAsk := pending != nil && pending.Reason == ReasonQueuedBehindAsk
	targetRef, isSticky := resolveDispatchTarget(def.Session, js.TargetSession)
	if pending != nil && (pending.Ref != "" || pending.StartMutationID != "") {
		targetRef = pending.Ref
	}
	instanceID := ""
	if targetRef == "" && pending != nil && pending.StartMutationID != "" {
		launch, found, err := l.lookupAcceptedStart(ctx, pending, []string{pending.StartMutationID})
		if err != nil {
			return Run{}, l.settleDispatchFailure(def, pending, runID, slot, "", err, now)
		}
		if found {
			return l.adopt(def, pending, launch, pending.StartedAt, true)
		}
	}
	if targetRef != "" {
		target, readErr := l.readDispatchTarget(ctx, def, targetRef)
		// Clear preserves the ref but replaces the journal. An empty receipt
		// there says nothing about whether the original session ran this slot.
		if readErr == nil && target.Exists && pending != nil && pending.InstanceID != "" && target.InstanceID != pending.InstanceID {
			return Run{}, l.recordTerminalOutcome(def, pending, slot, StatusInterrupted, ReasonTargetMissing, "", now)
		}
		if readErr == nil && target.Exists && pending != nil &&
			(target.ActiveTurn && !queuedBehindAsk || pending.StartMutationID != "") {
			accepted, found, err := l.lookupAcceptedStart(ctx, pending, pendingStartMutationIDs(def, slot, pending))
			if err == nil && found {
				return l.adopt(def, pending, accepted, pending.StartedAt, false)
			}
			readErr = err
		}
		if ctx.Err() != nil {
			return Run{}, ctx.Err()
		}
		switch {
		case errors.Is(readErr, ErrTargetMissing) || (readErr == nil && !target.Exists):
			if isSticky && (pending == nil || pending.StartMutationID == "") {
				targetRef = ""
			} else {
				return Run{}, l.recordTerminalOutcome(def, pending, slot, StatusInterrupted, ReasonTargetMissing, "", now)
			}
		case errors.Is(readErr, errProjectMismatch):
			return Run{}, l.recordTerminalOutcome(def, pending, slot, StatusSkipped, ReasonProjectMismatch, "", now)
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
	if pending == nil {
		pending = &PendingAttempt{RunID: runID, Slot: slot, Project: def.Project}
	}
	pending.Ref, pending.InstanceID = targetRef, instanceID
	pending.StartMutationID = scheduledStartMutationID(def, slot, pending)
	return l.dispatch(ctx, def, *pending, !retryingPending || targetRef == "")
}

func (l *Loop) settleDispatchFailure(def Definition, pending *PendingAttempt, runID string, slot time.Time, targetRef string, err error, now time.Time) error {
	reason := ReasonTargetBusy
	if pending != nil && pending.Reason == ReasonQueuedBehindAsk {
		reason = ReasonQueuedBehindAsk
	} else if errors.Is(err, errProjectUnknown) {
		reason = ReasonTargetUnavailable
	} else if pending != nil && pending.InterruptedTurnID != "" {
		reason = ReasonInterruptPending
	}
	switch {
	case errors.Is(err, errProjectMismatch):
		return l.recordTerminalOutcome(def, pending, slot, StatusSkipped, ReasonProjectMismatch, "", now)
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

func (l *Loop) lookupAcceptedStart(ctx context.Context, pending *PendingAttempt, mutationIDs []string) (LaunchResult, bool, error) {
	project := cmp.Or(pending.Project, callerProject(ctx))
	if err := l.checkProject(ctx, project, pending.Ref, pending.CWD); err != nil {
		return LaunchResult{}, false, err
	}
	res := LaunchResult{Ref: pending.Ref, SessionID: pending.SessionID, InstanceID: pending.InstanceID}
	if res.Ref == "" {
		// A launch has two distinct keys. The hub commits the session before
		// submitting its initial input, which can outlive the creation reply.
		launch, initialID, err := l.adapter.LookupLaunch(pending.StartMutationID)
		if err != nil || launch.Ref == "" {
			return LaunchResult{}, false, err
		}
		if err := l.checkProject(ctx, project, launch.Ref, ""); err != nil {
			return LaunchResult{}, false, err
		}
		if launch.TurnID != "" || initialID == "" {
			return launch, launch.TurnID != "", nil
		}
		res, mutationIDs = launch, []string{initialID}
	}
	lookupCtx, cancelLookup := l.adapterCallContext(ctx)
	defer cancelLookup()
	accepted, found, err := l.adapter.LookupAcceptedStart(lookupCtx, res.Ref, mutationIDs)
	if err != nil || !found {
		return LaunchResult{}, false, err
	}
	if res.InstanceID != "" && accepted.InstanceID != "" && res.InstanceID != accepted.InstanceID {
		return LaunchResult{}, false, ErrTargetMissing
	}
	res.SessionID = cmp.Or(accepted.SessionID, res.SessionID)
	res.InstanceID = cmp.Or(accepted.InstanceID, res.InstanceID)
	res.TurnID = accepted.TurnID
	return res, true, nil
}

// A manual start, disabled slot or superseded definition can only recover a
// receipt. Never submit the prompt to find out what happened.
func (l *Loop) reconcilePending(ctx context.Context, job loadedJob, js *JobState, reason string, now time.Time) (*JobState, error) {
	def := job.def
	pending := js.Pending
	reloadAfter := func(err error) (*JobState, error) {
		if err != nil {
			return js, err
		}
		return l.loadJobState(def.ID)
	}
	if pending.StartMutationID != "" {
		accepted, found, lookupErr := l.lookupAcceptedStart(ctx, pending, []string{pending.StartMutationID})
		if ctx.Err() != nil {
			return js, ctx.Err()
		}
		switch {
		case errors.Is(lookupErr, errProjectMismatch):
			return reloadAfter(l.recordTerminalOutcome(def, pending, pending.Slot, StatusSkipped, ReasonProjectMismatch, "", now))
		case lookupErr != nil && !errors.Is(lookupErr, ErrTargetMissing):
			if pending.Manual || reason == ReasonDisabled {
				return js, nil
			}
			if now.Sub(pending.Slot) > def.Grace {
				unresolved := *pending
				unresolved.Reason = ReasonTargetUnavailable
				return reloadAfter(l.recordTerminalOutcome(def, &unresolved, pending.Slot, StatusMissed, ReasonGraceExpired, lookupErr.Error(), now))
			}
			_, err := l.persistPending(def, pending.RunID, pending.Slot, ReasonTargetUnavailable, lookupErr.Error(), pending.InterruptedTurnID, pending.Ref, nil, now)
			return js, err
		case lookupErr == nil && found:
			bind := pending.Ref == "" && pending.Slot.After(definitionSlotAnchor(def.CreatedAt, job.fileMtime))
			if pending.Manual {
				bind = pending.StickyRevision != "" && pending.StickyRevision == def.stickyRevision
			}
			_, err := l.adopt(def, pending, accepted, pending.StartedAt, bind)
			return reloadAfter(err)
		}
	}
	if pending.Manual {
		return reloadAfter(l.clearPending(def.ID, def.KeepRuns))
	}
	if reason == ReasonGraceExpired {
		return reloadAfter(l.recordTerminalOutcome(def, pending, pending.Slot, StatusMissed, reason, "", now))
	}
	return l.cancelPendingJob(def, now, reason)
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
	current, readErr := l.readDispatchTarget(ctx, def, targetRef)
	if ctx.Err() != nil {
		return pending, scheduledInterruptContinue, ctx.Err()
	}
	switch {
	case errors.Is(readErr, ErrTargetMissing) || (readErr == nil && !current.Exists):
		if isSticky {
			return pending, scheduledInterruptReplace, nil
		}
		return pending, scheduledInterruptFinalized, l.recordTerminalOutcome(def, pending, slot, StatusInterrupted, ReasonTargetMissing, "", now)
	case errors.Is(readErr, errProjectMismatch):
		return pending, scheduledInterruptFinalized, l.recordTerminalOutcome(def, pending, slot, StatusSkipped, ReasonProjectMismatch, "", now)
	case readErr != nil:
		updated, err := l.persistPending(def, runID, slot, ReasonTargetUnavailable, readErr.Error(), "", targetRef, nil, now)
		return updated, scheduledInterruptWait, err
	case current.InstanceID != target.InstanceID || !current.ActiveTurn || strings.TrimSpace(current.ActiveTurnID) != turnID:
		// The target changed after the dispatch read; do not interrupt a turn
		// the scheduler never classified as interruptible.
		updated, err := l.persistPending(def, runID, slot, ReasonTargetBusy, "", "", targetRef, nil, now)
		return updated, scheduledInterruptWait, err
	}
	if err := l.checkTarget(ctx, def, targetRef); err != nil {
		return pending, scheduledInterruptWait, l.settleDispatchFailure(def, pending, runID, slot, targetRef, err, now)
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
	updated := PendingAttempt{
		Project:           def.Project,
		RunID:             runID,
		Slot:              slot,
		Reason:            reason,
		StartedAt:         now,
		InterruptedTurnID: interruptedTurnID,
		Ref:               ref,
		SessionID:         sessionIDFromRef(ref),
		Error:             errText,
	}
	if ref == "" {
		updated.CWD = def.CWD
	}
	_, err := l.mutateJob(def.ID, def.KeepRuns, func(cur *JobState) bool {
		p := cur.Pending
		if p != nil && p.Slot.Equal(slot) && p.RunID == runID {
			updated = *p
			updated.Reason, updated.Error = reason, errText
			updated.InterruptedTurnID = cmp.Or(interruptedTurnID, p.InterruptedTurnID)
		}
		changed := p == nil || *p != updated
		cur.Pending = &updated
		if notice != nil {
			notice.Project, notice.CWD = cur.Pending.Project, cur.Pending.CWD
			changed = addNotice(cur, *notice) || changed
		}
		return changed
	})
	if err != nil {
		return nil, err
	}
	return &updated, nil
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
			run.Project, run.Ref, run.CWD = pending.Project, pending.Ref, pending.CWD
			run.Manual = pending.Manual
			cur.Pending = nil
		} else {
			run.Project = def.Project
			run.Ref, _ = resolveDispatchTarget(def.Session, cur.TargetSession)
			if run.Ref == "" {
				run.CWD = def.CWD
			}
		}
		notice.Project, notice.Ref, notice.CWD = run.Project, run.Ref, run.CWD
		cur.Runs = append([]Run{run}, cur.Runs...)
		if !run.Manual {
			advanceLastSlot(cur, slot)
			addNotice(cur, notice)
		}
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

// Persist the precise destination before sending. A sticky fallback changes
// the operation from turn/start to thread/start and needs its own saved target.
func (l *Loop) dispatch(ctx context.Context, def Definition, p PendingAttempt, updateStickyTarget bool) (Run, error) {
	p.StartedAt, p.Error = l.adapter.Now().UTC().Truncate(time.Second), ""
	p.SessionID, p.CWD = sessionIDFromRef(p.Ref), ""
	if p.Ref == "" {
		p.CWD = def.CWD
		if p.Manual {
			p.StickyRevision = def.stickyRevision
		}
	}
	if _, err := l.mutateJob(def.ID, def.KeepRuns, func(cur *JobState) bool {
		cur.Pending = &p
		return true
	}); err != nil {
		return Run{}, err
	}
	res, err := l.sendStart(ctx, def, p)
	if err == nil {
		return l.adopt(def, &p, res, l.adapter.Now().UTC().Truncate(time.Second), updateStickyTarget)
	}
	if p.Ref != "" && def.Session == SessionSticky && errors.Is(err, ErrTargetMissing) {
		p.Ref, p.InstanceID = "", ""
		return l.dispatch(ctx, def, p, true)
	}
	if p.Manual {
		if errors.Is(err, ErrTargetMissing) || errors.Is(err, ErrTargetBusy) || errors.Is(err, ErrLaunchRejected) ||
			errors.Is(err, errProjectMismatch) || errors.Is(err, errProjectUnknown) {
			return Run{}, errors.Join(err, l.clearPending(def.ID, def.KeepRuns))
		}
		return Run{}, err
	}
	if ctx.Err() != nil {
		return Run{}, ctx.Err()
	}
	return Run{}, l.settleDispatchFailure(def, &p, p.RunID, p.Slot, p.Ref, err, p.StartedAt)
}

func (l *Loop) sendStart(ctx context.Context, def Definition, p PendingAttempt) (LaunchResult, error) {
	if err := l.checkTarget(ctx, def, p.Ref); err != nil {
		return LaunchResult{}, err
	}
	startCtx, cancel := l.adapterDispatchContext(ctx)
	defer cancel()
	if p.Ref != "" {
		res, err := l.adapter.StartTurn(startCtx, TurnInput{Ref: p.Ref, ExpectedInstanceID: p.InstanceID, ClientMutationID: p.StartMutationID, Input: def.Prompt})
		return LaunchResult{Ref: p.Ref, SessionID: res.SessionID, InstanceID: cmp.Or(res.InstanceID, p.InstanceID), TurnID: res.TurnID}, err
	}
	return l.adapter.CreateSession(startCtx, LaunchInput{
		JobID: def.ID, Model: def.Model, Effort: def.Effort, CWD: p.CWD,
		Input: def.Prompt, Sandbox: def.Sandbox, NonInteractive: true, ClientMutationID: p.StartMutationID,
	})
}

func (l *Loop) adopt(def Definition, p *PendingAttempt, res LaunchResult, startedAt time.Time, updateStickyTarget bool) (Run, error) {
	run := Run{RunID: p.RunID, Slot: p.Slot, Manual: p.Manual, Project: p.Project, Status: StatusRunning,
		Ref: normalizeRef(res.Ref, res.SessionID), SessionID: cmp.Or(res.SessionID, sessionIDFromRef(res.Ref)),
		InstanceID: res.InstanceID, TurnID: strings.TrimSpace(res.TurnID), StartedAt: startedAt}
	changed := false
	_, err := l.mutateJob(def.ID, def.KeepRuns, func(cur *JobState) bool {
		if cur.ActiveRun != nil {
			return false
		}
		cur.ActiveRun, cur.Pending = &run, nil
		if !run.Manual {
			advanceLastSlot(cur, run.Slot)
			addNotice(cur, Notice{Kind: NoticeKindDelivered, Slot: run.Slot, RunID: run.RunID, Reason: pendingDeliveryReason(p),
				Project: run.Project, At: startedAt, Ref: run.Ref, TurnID: run.TurnID})
		}
		if updateStickyTarget && def.Session == SessionSticky && run.Ref != "" {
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
	return run, nil
}

func advanceLastSlot(cur *JobState, slot time.Time) {
	if cur.LastSlot.Before(slot) {
		cur.LastSlot = slot
	}
}

func (l *Loop) settleRunning(ctx context.Context, job loadedJob, js *JobState, now time.Time) (*JobState, error) {
	run := *js.ActiveRun
	ref := refForRun(job.def, js, &run)
	if err := l.checkProject(ctx, run.Project, ref, ""); err != nil {
		return l.settleUnverifiedRun(job.def, js, err, now)
	}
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
	target, readErr := l.adapter.ReadTarget(readCtx, ref, run.Project != nil)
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
	if err := l.checkProject(ctx, run.Project, ref, ""); err != nil {
		return l.settleUnverifiedRun(job.def, js, err, now)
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

func (l *Loop) settleUnverifiedRun(def Definition, js *JobState, err error, now time.Time) (*JobState, error) {
	switch {
	case errors.Is(err, errProjectMismatch):
		return l.finishRun(def, js.ActiveRun.RunID, StatusSkipped, ReasonProjectMismatch, "", now)
	case errors.Is(err, ErrTargetMissing):
		return l.finishRun(def, js.ActiveRun.RunID, StatusInterrupted, ReasonTargetMissing, "", now)
	default:
		return js, nil // Keep the accepted run until membership is known.
	}
}

func (l *Loop) finishRun(def Definition, runID, status, reason, errText string, now time.Time) (*JobState, error) {
	return l.mutateJob(def.ID, def.KeepRuns, func(cur *JobState) bool {
		if cur.ActiveRun == nil || cur.ActiveRun.RunID != runID {
			return false
		}
		done := *cur.ActiveRun
		done.Status, done.Reason, done.Error, done.EndedAt = status, reason, errText, now
		if reason == ReasonProjectMismatch && !done.Manual {
			addNotice(cur, Notice{Kind: NoticeKindBlocked, Slot: done.Slot, At: now, Reason: reason, RunID: runID, Ref: done.Ref, Project: done.Project})
		}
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
	if run != nil && (run.Ref != "" || run.Project != nil) {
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
