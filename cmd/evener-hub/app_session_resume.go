package hub

import (
	"context"
	"errors"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

// withSessionResume runs a session-level mutation and, if it fails because the
// backing daemon has exited, resumes the session once and retries. This is the
// shared "exited == never-exited" contract (kata qp94): every user-reachable
// session mutation the hub advertises for a past thread must succeed by
// resuming the daemon, exactly as StartTurn/Compact/SetModel already do.
//
// The retry only fires when the ref is one the hub knows (a managed-launch
// source or a thread in the local past index) and the failure is a
// session-unavailable error — a live in-flight error or an unknown ref is
// returned unchanged so we never resurrect a session to mask a real fault.
//
// afterResume, when non-nil, runs between the resume and the retry. The resume
// tells subscribed clients to re-read but attaches no relay, so a mutation
// whose own change frame must reach them attaches one here, before the retry
// emits it.
func withSessionResume[R any](
	ctx context.Context,
	cfg hubcore.WebConfig,
	sources *appsource.Registry,
	ref string,
	clientMutationID string,
	afterResume func(appwire.ThreadResumeResponse) error,
	once func() (R, error),
) (R, error) {
	attempt := func() (R, error) {
		if clientMutationID == "" {
			return withSessionActionOwnership(ctx, cfg, ref, "", once)
		}
		return withDeletionTargetOwnership(ctx, cfg, ref, "", clientMutationID, once)
	}
	resp, err := attempt()
	if err == nil {
		noteDelivery(cfg, ref, "", nil)
		return resp, nil
	}
	if !isSessionUnavailableError(err) {
		return resp, err
	}
	if ref != "" && !hubKnowsRef(cfg, ref) {
		return resp, err
	}
	var resumed appwire.ThreadResumeResponse
	resume := func() (err error) {
		resumed, err = hubThreadAutoResume(ctx, cfg, sources, appwire.ThreadResumeParams{Ref: ref})
		return err
	}
	var resumeErr error
	if clientMutationID == "" {
		resumeErr = resume()
	} else {
		resumeErr = resumeForWaitingMessage(ctx, cfg, ref, "", resume)
	}
	if resumeErr != nil {
		var zero R
		if clientMutationID != "" {
			// A resume that failed because THIS CALLER'S target was deleted keeps
			// that deletion's outcome, named for this caller, rather than being
			// hidden behind blocked-unknown; a sibling-alias deletion in the
			// ownership group does not qualify. See mutationResumeFailureError.
			return zero, mutationResumeFailureError(cfg, ref, "", clientMutationID, resumeErr)
		}
		return zero, resumeErr
	}
	if afterResume != nil {
		if err := afterResume(resumed); err != nil {
			var zero R
			return zero, err
		}
	}
	// The retry runs because this request's resume made it possible, so its
	// failure is judged the same way turn/start's retry is: a failure that
	// names no clientMutationId is uncorrelated and must be wrapped so the
	// caller's mutation dispatcher can decide what to do with it (see
	// correlateRetryFailure). Only wrap when this request actually carries an
	// id to correlate against.
	resp, retryErr := attempt()
	noteDelivery(cfg, ref, "", retryErr)
	// The resumed daemon names the id it trimmed; rewrite it back to the
	// caller's own id before anything compares or returns it, so a canonical
	// match is recognized and the response still carries exactly the id the
	// caller submitted.
	retryErr = adoptCallerMutationID(retryErr, clientMutationID)
	if retryErr == nil || clientMutationID == "" {
		return resp, retryErr
	}
	if wrapped := correlateRetryFailure(clientMutationID, retryErr); wrapped != nil {
		var zero R
		return zero, wrapped
	}
	return resp, retryErr
}

// resumeForWaitingMessage runs the resume a message needs. Clients offer a
// refused message again every few seconds, each on its own, and a resume that
// cannot succeed yet would start another process for every offer. After a
// failure the offers get that failure until the session's pause is over. An
// action a person asks for directly never waits for it.
func resumeForWaitingMessage(ctx context.Context, cfg hubcore.WebConfig, ref, threadID string, resume func() error) error {
	sessionID := deletionThreadID(ref, threadID)
	if cfg.ResumeLocks != nil {
		// Offers that come while one resumes wait for it, so they share its
		// failure. The key is not the session's own, which the resume locks.
		offers := cfg.ResumeLocks.For("offers " + sessionID)
		if err := offers.LockContext(ctx); err != nil {
			return err
		}
		defer offers.Unlock()
	}
	if err := cfg.ResumeLocks.PausedResume(sessionID); err != nil {
		return err
	}
	err := resume()
	if err != nil && resumeMayRecover(err) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		cfg.ResumeLocks.PauseResume(sessionID, err)
	}
	return err
}

// errDaemonDiedAgain is the failure of a resume whose daemon was gone again
// before it was of any use.
var errDaemonDiedAgain = errors.New("the session's daemon died right after it was started")

// noteDelivery records whether a daemon took a message, for the pause of its
// session's resumes. Only a daemon that took one ends the pause. One that a
// resume started, and that is gone before it did, counts as a failed resume.
func noteDelivery(cfg hubcore.WebConfig, ref, threadID string, err error) {
	sessionID := deletionThreadID(ref, threadID)
	switch {
	case err == nil:
		cfg.ResumeLocks.EndResumePause(sessionID)
	case isSessionUnavailableError(err) || isMutationOutcomeUnknownError(err):
		cfg.ResumeLocks.PauseResume(sessionID, errDaemonDiedAgain)
	}
}

// shutdownThreadTolerateExited runs thread/shutdown and treats an
// already-exited session as a no-op success. Shutdown's goal is a stopped
// daemon; if the session the hub knows is already gone, that goal is met, so
// we must NOT resurrect it just to kill it (kata qp94 carve-out). An unknown
// ref or any non-session-unavailable failure is still returned unchanged.
//
// A daemon that dies while it shuts down leaves what a crash leaves, so the
// session is kept from restarting by itself.
func shutdownThreadTolerateExited(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.ThreadShutdownParams) (shutdownErr error) {
	defer func() {
		if shutdownErr == nil {
			cfg.ResumeLocks.HoldCrashRestart(currentSessionID(cfg, params.Ref, ""), true)
		}
	}()
	if err := shutdownCleanupError(cfg, params.Ref); err != nil {
		return err
	}
	discoveryUncertain := false
	if ref, err := appwire.ParseRef(params.Ref); err == nil && ref.SourceID == appwire.LocalSourceID {
		decision, err := checkConfirmedStoppedWithoutClaim(ctx, cfg, ref.ThreadID, false, nil)
		if err != nil {
			return err
		}
		if decision.stopped {
			// Match the force-stop shortcut: report the stopped session only
			// after the roster re-lists, so the live/stopped projection does
			// not stay stale until the next watcher pass.
			refreshAfterForceStop(ctx, cfg)
			return nil
		}
		discoveryUncertain = decision.discoveryUncertain
	}
	action := func() (struct{}, error) {
		// A Resume can retain failed child cleanup while shutdown waits for
		// alias ownership, after the pre-check above already passed. Recheck
		// under ownership before the shutdown action.
		if err := shutdownCleanupError(cfg, params.Ref); err != nil {
			return struct{}{}, err
		}
		source, err := sourceForThread(sources, params.Ref, "")
		if err != nil {
			return struct{}{}, err
		}
		if err := ensureThreadActionAvailable(ctx, source, params.Ref, "", "shutdown"); err != nil {
			return struct{}{}, err
		}
		if err := checkProjectDaemonControl(ctx, source, params.Ref); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, source.ShutdownThread(ctx, params)
	}
	var err error
	if discoveryUncertain {
		// Strict discovery failed for a session already confirmed exited, so
		// the confirmed-stopped check could not prove the absence of a claim.
		// The resume-required refusal must not gate this fall-through:
		// shutdown never resurrects the session, and its goal — a stopped
		// daemon — is what durable authority already asserts. The tolerant
		// source attempt resolves the uncertainty from the other side under
		// deletion-fence ownership.
		_, err = withShutdownDiscoveryUncertainOwnership(ctx, cfg, params.Ref, "", action)
	} else {
		_, err = withSessionActionOwnership(ctx, cfg, params.Ref, "", action)
	}
	if err != nil && params.Ref != "" && hubKnowsRef(cfg, params.Ref) && isSessionUnavailableError(err) {
		// The fallback treats an unavailable session as successfully stopped;
		// a cleanup failure retained since the under-ownership recheck must
		// not become that success.
		if err := shutdownCleanupError(cfg, params.Ref); err != nil {
			return err
		}
		if cfg.Roster != nil {
			if err := hubRosterRefresh(ctx, cfg.Roster); err != nil {
				return appwire.Unavailable(err.Error())
			}
		}
		if restartErr := daemonRestartRequiredError(ctx, cfg, params.Ref, "", ""); restartErr != nil {
			return restartErr
		}
		return nil
	}
	return err
}

// withShutdownDiscoveryUncertainOwnership runs a shutdown source attempt when
// strict rendezvous discovery failed for a session already confirmed exited.
// It keeps deletion fencing and alias ownership but omits the session-action
// recovery gate: a ResumeRequired refusal is spurious here because shutdown
// manufactures no recovery obligation and an already-exited session reported
// by the source is the desired end state, not an error to mask. It rechecks
// resume admission under the reacquired ownership: the uncertain decision
// released the whole reservation group before this reacquire, so an explicit
// Resume can register in that window and be mid-launch here — it would finish
// launching after shutdown reported the session stopped, or have the daemon
// it just started shut down by the source action.
func withShutdownDiscoveryUncertainOwnership[R any](ctx context.Context, cfg hubcore.WebConfig, ref, threadID string, action func() (R, error)) (R, error) {
	return withDeletionTargetOwnership(ctx, cfg, ref, threadID, "", func() (R, error) {
		if err := shutdownResumeActiveError(cfg, ref); err != nil {
			var zero R
			return zero, err
		}
		return action()
	})
}

// shutdownResumeActiveError refuses shutdown while an explicit Resume is
// registered on the session's ownership group. The uncertain-discovery path
// rechecks it under reacquired ownership, the way shutdownCleanupError already
// rechecks retained child cleanup: the admission decision released the whole
// reservation group before the tolerant attempt reacquired the request's
// alias, so a Resume registered in that window is already mid-launch and must
// not be overlapped by the tolerant action.
func shutdownResumeActiveError(cfg hubcore.WebConfig, ref string) error {
	if parsed, err := appwire.ParseRef(ref); err == nil && parsed.SourceID == appwire.LocalSourceID && cfg.ResumeLocks != nil {
		if cfg.ResumeLocks.HasActiveResume(cfg.ResumeLocks.RecoveryAliases(parsed.ThreadID)) {
			return sessionResumeRequiredError()
		}
	}
	return nil
}

// shutdownCleanupError refuses shutdown while any Resume in the session's
// ownership group has unconfirmed child cleanup. It runs before ownership and
// again under it, because a Resume can report the failure while shutdown
// waits for the alias.
func shutdownCleanupError(cfg hubcore.WebConfig, ref string) error {
	if parsed, err := appwire.ParseRef(ref); err == nil && parsed.SourceID == appwire.LocalSourceID && cfg.ResumeLocks != nil {
		if err := cfg.ResumeLocks.ResumeCleanupErrorStrict(cfg.ResumeLocks.RecoveryAliases(parsed.ThreadID)); err != nil {
			return appwire.Unavailable(err.Error())
		}
	}
	return nil
}

func setGoalWithResume(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.GoalSetParams) (appwire.GoalSetResponse, error) {
	return relayWithResume(ctx, cfg, sources, params.Ref, "", "goal",
		func(source appsource.Source) (appwire.GoalSetResponse, error) {
			return source.GoalSet(ctx, params)
		})
}

// setNotesHumanWithResume relays notes/human/set to the owning source,
// resuming an exited session first like goal/set. The hub pre-flight gates on
// the shared-notes capability so an old daemon with a new hub fails closed
// instead of dropping writes.
func setNotesHumanWithResume(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.NotesHumanSetParams) (appwire.NotesHumanSetResponse, error) {
	return relayWithResume(ctx, cfg, sources, params.Ref, params.ClientMutationID, "shared-notes",
		func(source appsource.Source) (appwire.NotesHumanSetResponse, error) {
			return source.NotesHumanSet(ctx, params)
		})
}

// removeURLWithResume relays urls/remove to the owning source, resuming an
// exited session first like goal/set, gated on the shared-notes capability.
func removeURLWithResume(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.UrlsRemoveParams) (appwire.UrlsRemoveResponse, error) {
	return relayWithResume(ctx, cfg, sources, params.Ref, params.ClientMutationID, "shared-notes",
		func(source appsource.Source) (appwire.UrlsRemoveResponse, error) {
			return source.UrlsRemove(ctx, params)
		})
}

// threadActionAttempt resolves the owning source for ref, gates on the named
// thread action, and runs call. A refusal names clientMutationID when it is set.
func threadActionAttempt[R any](ctx context.Context, sources *appsource.Registry, ref, clientMutationID, action string, call func(appsource.Source) (R, error)) (R, error) {
	source, err := sourceForThread(sources, ref, "")
	if err != nil {
		var zero R
		return zero, err
	}
	if err := ensureThreadActionAvailable(ctx, source, ref, clientMutationID, action); err != nil {
		var zero R
		return zero, err
	}
	return call(source)
}

// relayWithResume runs threadActionAttempt and, when the session has exited,
// resumes it once and retries — the shared shape behind the notes/urls resume
// relays above.
func relayWithResume[R any](ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, ref, clientMutationID, action string, call func(appsource.Source) (R, error)) (R, error) {
	return withSessionResume(ctx, cfg, sources, ref, clientMutationID, nil, func() (R, error) {
		return threadActionAttempt(ctx, sources, ref, clientMutationID, action, call)
	})
}
