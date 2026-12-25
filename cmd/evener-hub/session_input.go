package hub

import (
	"context"
	"errors"
	"strings"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

func (o *sessionOperations) Start(ctx context.Context, params appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
	cfg, sources, relays := o.cfg, o.sources, o.relays
	if err := appwire.ValidateAskFence(params.ExpectedAskRevision, params.ExpectedAskBootGeneration); err != nil {
		return appwire.TurnStartResponse{}, err
	}
	if err := validateAppWireInputItems(params.Input); err != nil {
		return appwire.TurnStartResponse{}, appwire.InvalidParams(err.Error())
	}
	if err := requireClientMutationID(params.ClientMutationID); err != nil {
		return appwire.TurnStartResponse{}, err
	}
	resolved := false
	// initialPreDispatch records whether the ORIGINAL attempt is proven to
	// have failed before anything was dispatched: it stayed true only when the
	// first attempt never resolved a source. Any other first-attempt failure
	// resolved the source first, so it may have dispatched; see
	// retryAfterResume's not-accepted rule.
	initialPreDispatch := false
	attemptStart := func() (appwire.TurnStartResponse, error) {
		source, err := withDeletionTargetOwnership(ctx, cfg, params.Ref, params.ThreadID, params.ClientMutationID, func() (appsource.Source, error) {
			return resolveTurnStartSource(sources, params.Ref, params.ThreadID)
		})
		if err != nil {
			return appwire.TurnStartResponse{}, err
		}
		resolved = true
		resp, err := relays.startTurn(ctx, source, params)
		err = adoptCallerMutationResult(&resp.Receipt, err, params.ClientMutationID)
		return resp, err
	}
	// retryAfterResume runs the attempt a resume this request performed made
	// possible. A failure there that gives the caller no way to judge its own
	// mutation is wrapped in the resume path's own blocked-unknown envelope
	// (see blockedUnknownMutationError), so the prompt is retained for a
	// retry rather than left submitting forever.
	//
	// correlateRetryFailure's exemptions are consulted first, so a refusal
	// that already carries its own meaning is never rewritten: a refusal
	// naming this caller's mutation (recovery admission, daemon-restart-
	// required, a shape refusal) and a target deletion keep their own
	// outcome. Only a genuinely uncorrelated failure is left. It is reported
	// not-accepted only when the WHOLE operation is proven pre-dispatch --
	// both the retry and the original attempt failed before reaching a
	// source -- because a retry that fails source resolution proves nothing
	// about an earlier attempt that already reached a source and may have
	// applied the mutation before its response was lost. The caller's
	// cancellation is handled before either, since it is not a mutation
	// outcome at all.
	retryAfterResume := func() (appwire.TurnStartResponse, error) {
		resolved = false
		resp, err := attemptStart()
		noteDelivery(cfg, params.Ref, params.ThreadID, err)
		if err == nil {
			return resp, nil
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return resp, err
		}
		// The resumed daemon names the id it trimmed; rewrite it back to the
		// caller's own id before anything compares or returns it, so a
		// canonical match is recognized and the response still carries exactly
		// the id the caller submitted.
		err = adoptCallerMutationID(err, params.ClientMutationID)
		if wrapped := correlateRetryFailure(params.ClientMutationID, err); wrapped != nil {
			// A target deletion keeps its own outcome even pre-dispatch: a
			// deleted target never accepts the mutation, but the caller must
			// still be told the target is gone rather than re-offered it as
			// not-accepted. correlateRetryFailure hands it back enriched.
			if !resolved && initialPreDispatch && !isTargetDeletedError(err) {
				// Source resolution failed before the retry reached a source,
				// and the original attempt never reached one either, so nothing
				// was dispatched and the mutation's outcome is known -- not
				// accepted -- rather than unknown.
				return appwire.TurnStartResponse{}, appwire.MutationNotAccepted(params.ClientMutationID, err.Error())
			}
			return appwire.TurnStartResponse{}, wrapped
		}
		return resp, err
	}
	resumeCtx := withResumedForMutation(ctx, params.ClientMutationID)
	resumeParams := appwire.ThreadResumeParams{Ref: params.Ref, Session: params.ThreadID, Automatic: params.RequireIdle}
	// A scheduled start is no waiting message: its schedule decides when to ask
	// again.
	resumeSession := func() error {
		resume := func() error {
			_, err := resumeTurnStartThread(resumeCtx, cfg, sources, resumeParams)
			return err
		}
		if params.RequireIdle {
			return resume()
		}
		return resumeForWaitingMessage(ctx, cfg, params.Ref, params.ThreadID, resume)
	}
	handleResumeErr := func(resumeErr error) (appwire.TurnStartResponse, error) {
		if params.RequireIdle && (isSessionRecoveryAdmissionError(resumeErr) || isResumeRequiredWireError(resumeErr) || isDaemonRestartRequiredError(resumeErr)) {
			return appwire.TurnStartResponse{}, resumeErr
		}
		return appwire.TurnStartResponse{}, mutationResumeFailureError(cfg, params.Ref, params.ThreadID, params.ClientMutationID, resumeErr)
	}

	resp, err := attemptStart()
	if err == nil {
		noteDelivery(cfg, params.Ref, params.ThreadID, nil)
		return resp, nil
	}
	initialPreDispatch = !resolved
	if !resolved {
		if wire, ok := errors.AsType[appwire.WireError](err); ok && wire.Code == appwire.CodeInvalidParams {
			return appwire.TurnStartResponse{}, err
		}
		if isTargetDeletedError(err) || isDaemonRestartRequiredError(err) || isSessionRecoveryAdmissionError(err) {
			return appwire.TurnStartResponse{}, err
		}
		if params.RequireIdle {
			if stop, missingErr := requireIdleMissingTargetError(ctx, cfg, params, err); stop {
				return appwire.TurnStartResponse{}, missingErr
			}
		}
		if resumeErr := resumeSession(); resumeErr != nil {
			return handleResumeErr(resumeErr)
		}
		return retryAfterResume()
	}
	if isLifecycleRetiringError(err) {
		// The owning daemon refused the mutation because it is retiring and
		// still owns the session. Resolve the race under existing recovery
		// authority — admission fences, ownership alias locks, confirmed exit,
		// one resume — then retry the original request verbatim.
		if resumeErr := resumeAfterConfirmedRetirement(resumeCtx, cfg, sources, params); resumeErr != nil {
			// This path fails with refusals that name no mutation at all -- the
			// retirement/lifecycle "retiring" refusal, an ownership or roster
			// error, an admission fence -- and its ownership-group fence can
			// name a sibling alias, so hand it the same treatment as every
			// other resume failure (see mutationResumeFailureError), rather than
			// an unnamed error the client can never correlate.
			return handleResumeErr(resumeErr)
		}
		return retryAfterResume()
	}
	if params.RequireIdle && isSessionUnavailableError(err) {
		if stop, missingErr := requireIdleMissingTargetError(ctx, cfg, params, err); stop {
			return appwire.TurnStartResponse{}, missingErr
		}
	}
	if params.Ref != "" && !hubKnowsRef(cfg, params.Ref) {
		if !params.RequireIdle {
			return appwire.TurnStartResponse{}, err
		}
		if !hasSavedEntryForReadOrAlias(ctx, cfg, appwire.ThreadReadParams{Ref: params.Ref, ThreadID: params.ThreadID}) {
			return appwire.TurnStartResponse{}, err
		}
	}
	if !isSessionUnavailableError(err) {
		return appwire.TurnStartResponse{}, err
	}
	if resumeErr := resumeSession(); resumeErr != nil {
		return handleResumeErr(resumeErr)
	}
	return retryAfterResume()
}

type resumedForMutationKey struct{}

// withResumedForMutation names the turn/start a resume is for, so that a daemon
// the resume launches admits it behind the work it takes over (see
// hubcore.ResumeRequest.ResumedForMutation). The name reaches the daemon in its
// environment: an ID that no environment can carry is not named, and that
// message gets the daemon's ordinary answer.
func withResumedForMutation(ctx context.Context, clientMutationID string) context.Context {
	if len(clientMutationID) > 1024 || strings.ContainsRune(clientMutationID, 0) {
		return ctx
	}
	return context.WithValue(ctx, resumedForMutationKey{}, clientMutationID)
}

func resumedForMutation(ctx context.Context) string {
	id, _ := ctx.Value(resumedForMutationKey{}).(string)
	return id
}

func hasSavedEntryForReadOrAlias(ctx context.Context, cfg hubcore.WebConfig, readParams appwire.ThreadReadParams) bool {
	if _, ok := savedEntryForRead(ctx, cfg, readParams); ok {
		return true
	}
	targetID, local := localPastThreadID(readParams)
	if !local || targetID == "" {
		return false
	}
	if cfg.Past != nil {
		cfg.Past.RefreshOne(targetID)
		if _, ok := savedEntryForRead(ctx, cfg, readParams); ok {
			return true
		}
	}
	resolved, resolveErr := resolveMutationStatusTarget(cfg, targetID)
	if resolveErr != nil || resolved == "" || resolved == targetID {
		return false
	}
	aliasParams := readParams
	aliasParams.ThreadID = resolved
	if _, ok := savedEntryForRead(ctx, cfg, aliasParams); ok {
		return true
	}
	if cfg.Past != nil {
		cfg.Past.RefreshOne(resolved)
		if _, ok := savedEntryForRead(ctx, cfg, aliasParams); ok {
			return true
		}
	}
	return false
}

// requireIdleMissingTargetError checks whether a local target that failed live
// resolution or returned SessionUnavailable is absent from saved history. When
// absent and confirmed absent by the roster, it returns ResourceNotFound so
// local and remote callers alike distinguish nonexistent targets from live
// daemon exits. When absent with unconfirmed roster state, it returns the
// original transient error without attempting to spawn a nonexistent session.
func requireIdleMissingTargetError(ctx context.Context, cfg hubcore.WebConfig, params appwire.TurnStartParams, origErr error) (bool, error) {
	readParams := appwire.ThreadReadParams{Ref: params.Ref, ThreadID: params.ThreadID}
	targetID, local := localPastThreadID(readParams)
	if !local {
		return false, nil
	}
	if hasSavedEntryForReadOrAlias(ctx, cfg, readParams) {
		return false, nil
	}
	if targetID != "" {
		if _, resolveErr := resolveMutationStatusTarget(cfg, targetID); resolveErr != nil {
			return true, origErr
		}
	}
	if cfg.Roster != nil && !rosterEstablishesAbsence(ctx, cfg, readParams) {
		return true, origErr
	}
	return true, appwire.ResourceNotFound("session not found: " + params.Ref)
}

func (o *sessionOperations) Steer(ctx context.Context, params appwire.TurnSteerParams) (appwire.TurnSteerResponse, error) {
	cfg, sources := o.cfg, o.sources
	if err := appwire.ValidateAskFence(params.ExpectedAskRevision, params.ExpectedAskBootGeneration); err != nil {
		return appwire.TurnSteerResponse{}, err
	}
	if err := validateAppWireInputItems(params.Input); err != nil {
		return appwire.TurnSteerResponse{}, appwire.InvalidParams(err.Error())
	}
	if err := requireClientMutationID(params.ClientMutationID); err != nil {
		return appwire.TurnSteerResponse{}, err
	}
	ref := params.Ref
	if ref == "" && params.ThreadID != "" {
		ref = localAppRef(params.ThreadID)
	}
	// The client steered a turn it still showed at work. The words are the
	// user's and belong in the session even if its daemon has stopped since,
	// so steer resumes it as Queue does. The daemon runs a turn for steering
	// it accepts while idle.
	resp, err := withSessionResume(ctx, cfg, sources, ref, params.ClientMutationID, nil, func() (appwire.TurnSteerResponse, error) {
		source, err := sourceForThread(sources, params.Ref, params.ThreadID)
		if err != nil {
			return appwire.TurnSteerResponse{}, err
		}
		if err := prepareInputMode(ctx, source, params.Ref, params.ThreadID, params.Input, params.ExpectedAskRevision, params.ExpectedAskBootGeneration, nil); err != nil {
			return appwire.TurnSteerResponse{}, err
		}
		return source.SteerTurn(ctx, params)
	})
	err = adoptCallerMutationResult(&resp.Receipt, err, params.ClientMutationID)
	return resp, err
}

func (o *sessionOperations) Queue(ctx context.Context, params appwire.TurnQueueParams) (appwire.TurnQueueResponse, error) {
	cfg, sources := o.cfg, o.sources
	if err := appwire.ValidateAskFence(params.ExpectedAskRevision, params.ExpectedAskBootGeneration); err != nil {
		return appwire.TurnQueueResponse{}, err
	}
	if err := validateAppWireInputItems(params.Input); err != nil {
		return appwire.TurnQueueResponse{}, appwire.InvalidParams(err.Error())
	}
	if err := requireClientMutationID(params.ClientMutationID); err != nil {
		return appwire.TurnQueueResponse{}, err
	}
	// A queued message is a session mutation a past thread advertises, so it
	// carries the same exited == never-exited contract as turn/start: the hub
	// resumes the session and retries the write (withSessionResume). Without
	// it a queue write against a thread whose daemon has exited was refused
	// outright, which is exactly the route the web composer chooses for a
	// message sent while it already has a send in flight against a finished
	// session (appwire-client/typescript/sendQueueAvailability.ts) — so the
	// message was dropped instead of being queued behind the resume that send
	// had started.
	resp, err := withSessionResume(ctx, cfg, sources, params.Ref, params.ClientMutationID, nil, func() (appwire.TurnQueueResponse, error) {
		source, err := sourceForThread(sources, params.Ref, "")
		if err != nil {
			return appwire.TurnQueueResponse{}, err
		}
		if err := prepareInputMode(ctx, source, params.Ref, "", params.Input, params.ExpectedAskRevision, params.ExpectedAskBootGeneration, nil); err != nil {
			return appwire.TurnQueueResponse{}, err
		}
		return source.QueueTurn(ctx, params)
	})
	err = adoptCallerMutationResult(&resp.Receipt, err, params.ClientMutationID)
	return resp, err
}
