package hub

import (
	"context"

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
// afterResume, when non-nil, runs between the resume and the retry. A mutation
// whose change is published only as a live notification needs it: the
// auto-resume starts a daemon but no relay, so without re-attaching one the
// retry's thread/*/changed frame is emitted into nothing and a subscribed
// client keeps its pre-resume value until some other read or reconnect.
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
		return resp, nil
	}
	if !isSessionUnavailableError(err) {
		return resp, err
	}
	if ref != "" && !hubKnowsRef(cfg, ref) {
		return resp, err
	}
	resumed, resumeErr := hubThreadAutoResume(ctx, cfg, sources, appwire.ThreadResumeParams{Ref: ref})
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

// shutdownThreadTolerateExited runs thread/shutdown and treats an
// already-exited session as a no-op success. Shutdown's goal is a stopped
// daemon; if the session the hub knows is already gone, that goal is met, so
// we must NOT resurrect it just to kill it (kata qp94 carve-out). An unknown
// ref or any non-session-unavailable failure is still returned unchanged.
func shutdownThreadTolerateExited(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.ThreadShutdownParams) error {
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
	return relaySharedNotesWithResume(ctx, cfg, sources, params.Ref, params.ClientMutationID,
		func(source appsource.Source) (appwire.NotesHumanSetResponse, error) {
			return source.NotesHumanSet(ctx, params)
		})
}

// removeURLWithResume relays urls/remove to the owning source, resuming an
// exited session first like goal/set, gated on the shared-notes capability.
func removeURLWithResume(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.UrlsRemoveParams) (appwire.UrlsRemoveResponse, error) {
	return relaySharedNotesWithResume(ctx, cfg, sources, params.Ref, params.ClientMutationID,
		func(source appsource.Source) (appwire.UrlsRemoveResponse, error) {
			return source.UrlsRemove(ctx, params)
		})
}

// relaySharedNotesWithResume is relayWithResume for the two shared-notes verbs.
// Its capability gate admits one more thread than the plain capability check:
// a harness-failed opted-in ACP root withholds SharedNotes because no future
// input reaches its harness, yet the owner keeps serving the saved whiteboard
// the verbs write. The owner still refuses any verb it does not serve, so an
// old daemon or a root without the opt-in fails at the call.
func relaySharedNotesWithResume[R any](ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, ref, clientMutationID string, call func(appsource.Source) (R, error)) (R, error) {
	return withSessionResume(ctx, cfg, sources, ref, clientMutationID, nil, func() (R, error) {
		return sharedNotesActionAttempt(ctx, cfg, sources, ref, call)
	})
}

// sharedNotesActionAttempt resolves the owning source and admits the call when
// the thread advertises SharedNotes, or when it is a harness-failed ACP root
// whose persisted session metadata records the MCP tools opt-in.
func sharedNotesActionAttempt[R any](ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, ref string, call func(appsource.Source) (R, error)) (R, error) {
	var zero R
	source, err := sourceForThread(sources, ref, "")
	if err != nil {
		return zero, err
	}
	resp, err := source.ReadThread(ctx, appwire.ThreadReadParams{Ref: ref, IncludeTurns: false})
	if err != nil {
		return zero, err
	}
	if !resp.Thread.Evener.Capabilities.SharedNotes && !servesSavedSharedNotes(ctx, cfg, ref, resp.Thread) {
		return zero, appwire.Unavailable("shared-notes is not available for this session")
	}
	return call(source)
}

// servesSavedSharedNotes reports whether a live thread that withholds the
// SharedNotes capability still serves its saved whiteboard: it carries a
// harness-failure envelope and its persisted metadata records the MCP tools
// opt-in, so the headless note and URL verbs are registered on its owner.
func servesSavedSharedNotes(ctx context.Context, cfg hubcore.WebConfig, ref string, thread appwire.Thread) bool {
	if thread.Evener.Failure == nil {
		return false
	}
	entry, ok := savedEntryForRead(ctx, cfg, appwire.ThreadReadParams{Ref: ref})
	return ok && entry.Meta.MCPToolsEnabled
}

// threadActionAttempt resolves the owning source for ref, gates on the named
// thread action, and runs call.
func threadActionAttempt[R any](ctx context.Context, sources *appsource.Registry, ref, action string, call func(appsource.Source) (R, error)) (R, error) {
	source, err := sourceForThread(sources, ref, "")
	if err != nil {
		var zero R
		return zero, err
	}
	if err := ensureThreadActionAvailable(ctx, source, ref, "", action); err != nil {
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
		return threadActionAttempt(ctx, sources, ref, action, call)
	})
}
