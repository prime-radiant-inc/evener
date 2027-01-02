package hub

import (
	"context"
	"strings"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

func (o *sessionOperations) resolveApproval(ctx context.Context, params appwire.SandboxEscalationResolveParams) (appwire.EmptyResponse, error) {
	cfg, sources := o.cfg, o.sources
	return withSessionActionOwnership(ctx, cfg, params.Ref, params.ThreadID, func() (appwire.EmptyResponse, error) {
		if err := refreshDaemonRestartRequiredError(ctx, cfg, params.Ref, params.ThreadID, ""); err != nil {
			return appwire.EmptyResponse{}, err
		}
		source, err := sourceForThread(sources, params.Ref, params.ThreadID)
		if err != nil {
			return appwire.EmptyResponse{}, err
		}
		return appwire.EmptyResponse{}, source.ResolveSandboxEscalation(ctx, params)
	})
}

// Control dispatches a validated closed union into the existing human owners.
// No user-selected RPC method name is ever sent to a dispatcher.
func (o *sessionOperations) Control(ctx context.Context, request appwire.SessionControlRequest) (appwire.SessionControlResponse, error) {
	var out appwire.SessionControlResponse
	if err := request.Validate(); err != nil {
		return out, err
	}
	switch request.Action {
	case "approval":
		result, err := o.resolveApproval(ctx, *request.Approval)
		out.Result = result
		return out, err
	case "resume":
		var (
			result appwire.ThreadResumeResponse
			err    error
		)
		if request.Resume.Automatic {
			result, err = hubThreadAutoResume(ctx, o.cfg, o.sources, *request.Resume)
		} else {
			result, err = hubThreadResume(ctx, o.cfg, o.sources, *request.Resume)
		}
		out.Resume = &result
		return out, err
	case "fork":
		result, err := hubThreadFork(ctx, o.cfg, o.sources, *request.Fork)
		out.Fork = &result
		return out, err
	case "clear":
		result, err := clearThreadControl(ctx, o.cfg, o.sources, *request.Clear)
		out.Clear = &result
		return out, err
	case "model":
		return out, setThreadModelWithResume(ctx, o.cfg, o.sources, o.relays, *request.Model)
	case "vision_model":
		return out, setThreadVisionModelWithResume(ctx, o.cfg, o.sources, *request.VisionModel)
	case "reasoning_effort":
		_, err := setReasoningEffortControl(ctx, o.cfg, o.sources, o.relays, *request.ReasoningEffort)
		return out, err
	case "compact":
		return out, compactThreadWithResume(ctx, o.cfg, o.sources, *request.Compact)
	case "drain_queue":
		result, err := drainQueueControl(ctx, o.cfg, o.sources, *request.DrainQueue)
		out.DrainQueue = &result
		return out, err
	case "promote_queued":
		result, err := promoteQueuedControl(ctx, o.cfg, o.sources, *request.PromoteQueued)
		out.PromoteQueued = &result
		return out, err
	case "cancel_queued":
		result, err := cancelQueuedControl(ctx, o.cfg, o.sources, *request.CancelQueued)
		out.CancelQueued = &result
		return out, err
	case "rename":
		result, err := setThreadName(ctx, o.server, o.cfg, o.sources, o.navigation, *request.Rename)
		out.Result = result
		return out, err
	case "goal":
		result, err := setGoalWithResume(ctx, o.cfg, o.sources, *request.Goal)
		out.Goal = &result
		return out, err
	case "human_notes":
		result, err := setNotesHumanWithResume(ctx, o.cfg, o.sources, *request.HumanNotes)
		err = adoptCallerMutationResult(&result.Receipt, err, request.HumanNotes.ClientMutationID)
		out.HumanNotes = &result
		return out, err
	case "remove_url":
		result, err := removeURLWithResume(ctx, o.cfg, o.sources, *request.RemoveURL)
		out.RemoveURL = &result
		return out, adoptFailureClientMutationID(err, request.RemoveURL.ClientMutationID)
	case "archive":
		result, err := archiveSet(ctx, o.cfg, o.sources, o.navigation, *request.Archive)
		out.Archive = &result
		return out, err
	case "delete":
		if o.navigation == nil || o.navigation.deleteSession == nil {
			return out, appwire.Unavailable("session deletion unavailable")
		}
		result, err := o.navigation.deleteSession(ctx, *request.Delete)
		out.Delete = &result
		return out, err
	case "pin":
		result, err := pinAssign(ctx, o.cfg, o.navigation, o.resolve, *request.Pin)
		out.Pin = &result
		return out, err
	case "unpin":
		result, err := pinUnpin(ctx, o.cfg, o.navigation, o.resolve, *request.Unpin)
		out.Unpin = &result
		return out, err
	case "seen":
		result, err := sessionSeenSet(ctx, o.cfg, o.navigation, *request.Seen, time.Now())
		out.Seen = &result
		return out, err
	}
	return out, appwire.InvalidParams("unknown session control action")
}

func (o *sessionOperations) Stop(ctx context.Context, request appwire.SessionStopRequest) (appwire.SessionStopResponse, error) {
	var out appwire.SessionStopResponse
	if err := request.Validate(); err != nil {
		return out, err
	}
	switch request.Mode {
	case "interrupt":
		result, err := interruptTurnControl(ctx, o.cfg, o.sources, *request.Interrupt)
		out.Interrupt = &result
		return out, err
	case "delegate":
		params := *request.Delegate
		// Only this owner needs the root alias: the addressed descendant ref
		// remains untouched in every other Manager operation.
		summary, err := readSessionActivity(ctx, o.cfg, o.sources, params.Ref, func(source appsource.Source) (appwire.SessionActivitySummary, error) {
			return source.ThreadActivityRead(ctx, appwire.SessionActivityReadParams{Ref: params.Ref})
		}, func(entry hubcore.PastEntry) (appwire.SessionActivitySummary, error) {
			return appwire.SessionActivitySummary{}, appwire.Unavailable("delegate stop needs live owner ancestry")
		})
		if err != nil {
			return out, err
		}
		if !summary.Context.AncestryKnown || summary.Context.RootRef == "" {
			return out, appwire.Unavailable("delegate owner ancestry unavailable")
		}
		if summary.Context.DelegateID != "" && summary.Context.DelegateID != params.DelegateID {
			return out, appwire.InvalidParams("delegateId does not match addressed descendant")
		}
		if allowed := projectTargets(ctx); allowed != nil {
			root, err := checkProjectStop(ctx, o.sources, allowed, params.Ref, summary.Context, request)
			if err != nil {
				return out, err
			}
			params.Ref = root
		} else {
			params.Ref = summary.Context.RootRef
		}
		params.ThreadID = ""
		result, err := stopDelegateControl(ctx, o.cfg, o.sources, params)
		out.Delegate = &result
		return out, err
	case "job":
		return stopJobControl(ctx, o.cfg, o.sources, request)
	case "owned_delegate":
		return stopJobControl(ctx, o.cfg, o.sources, request)
	case "shutdown":
		return out, shutdownThreadTolerateExited(ctx, o.cfg, o.sources, *request.Shutdown)
	case "force_stop":
		return out, forceStopThread(ctx, o.cfg, *request.ForceStop, o.sources)
	}
	return out, appwire.InvalidParams("unknown session stop mode")
}

// A resumed delegate may run in its own daemon under a historical tree root.
func projectStopOwner(allowed func(string) bool, ref string, activity appwire.SessionActivityContext) (string, error) {
	root := managerOwnerRef(ref, activity.RootRef)
	if !allowed(root) || !allowed(managerOwnerRef(ref, activity.Ref)) || !allowed(managerOwnerRef(ref, localAppRef(activity.SessionID))) {
		return "", appwire.InvalidRequest("stop owner is not confirmed in this project")
	}
	return root, nil
}

// A stop can name a root and select a different session by delegate ID.
// Single-run stops leave children running; owned stops cancel the subtree.
func checkProjectStop(ctx context.Context, sources *appsource.Registry, allowed func(string) bool, ref string, activity appwire.SessionActivityContext, request appwire.SessionStopRequest) (string, error) {
	root, err := projectStopOwner(allowed, ref, activity)
	if err != nil || request.Job != nil {
		return root, err
	}
	source, err := sourceForThread(sources, root, "")
	if err != nil {
		return "", err
	}
	return checkProjectDelegates(ctx, source, allowed, root, &request)
}

// Clear and shutdown close the daemon's whole delegate tree, as does force stop.
func checkProjectDaemonControl(ctx context.Context, source appsource.Source, ref string) error {
	allowed := projectTargets(ctx)
	if allowed == nil {
		return nil
	}
	_, err := checkProjectDelegates(ctx, source, allowed, ref, nil)
	return err
}

func checkProjectDelegates(ctx context.Context, source appsource.Source, allowed func(string) bool, root string, delegateStop *appwire.SessionStopRequest) (string, error) {
	wholeDaemon := delegateStop == nil
	singleDelegate := !wholeDaemon && delegateStop.Delegate != nil
	params := appwire.SessionActivityListParams{Ref: root, Scope: appwire.SessionActivityScopeSubtree}
	var targetConfirmed bool
	var confirmed map[string]bool
	var children map[string][]string
	if !wholeDaemon && !singleDelegate {
		confirmed = make(map[string]bool)
		children = make(map[string][]string)
	}
	for {
		page, err := source.ThreadDelegatesList(ctx, params)
		if err != nil {
			return "", err
		}
		if wholeDaemon {
			if page.Scope != params.Scope || (page.Page.Complete && !page.Context.AncestryKnown) {
				return "", appwire.InvalidRequest("daemon ownership is not confirmed in this project")
			}
			root, err = projectStopOwner(allowed, params.Ref, page.Context)
			if err != nil {
				return "", err
			}
		}
		for _, row := range page.Delegates {
			inProject := managerOwnerRef(root, row.RootRef) == root &&
				allowed(managerOwnerRef(root, row.OwnerRef)) && allowed(managerOwnerRef(root, row.ChildRef))
			switch {
			case wholeDaemon:
				if !inProject {
					return "", appwire.InvalidRequest("delegate subtree is not confirmed in this project")
				}
			case singleDelegate:
				if row.DelegateID == delegateStop.Delegate.DelegateID {
					targetConfirmed = inProject
				}
			default:
				confirmed[row.DelegateID] = inProject
				children[row.ParentDelegateID] = append(children[row.ParentDelegateID], row.DelegateID)
			}
		}
		if page.Page.Complete && len(page.Page.Issues) == 0 {
			break
		}
		if page.Page.NextCursor == "" || page.Page.NextCursor == params.Cursor || len(page.Page.Issues) != 0 {
			return "", appwire.InvalidRequest("delegate tree is incomplete")
		}
		params.Cursor = page.Page.NextCursor
	}
	if wholeDaemon {
		return root, nil
	}
	if singleDelegate {
		if !targetConfirmed {
			return "", appwire.InvalidRequest("delegate is not confirmed in this project")
		}
		return root, nil
	}
	pending := []string{delegateStop.OwnedDelegate.DelegateID}
	for len(pending) > 0 {
		id := pending[0]
		if !confirmed[id] {
			return "", appwire.InvalidRequest("delegate subtree is not confirmed in this project")
		}
		delete(confirmed, id)
		pending = append(pending[1:], children[id]...)
	}
	return root, nil
}

func stopJobControl(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, request appwire.SessionStopRequest) (appwire.SessionStopResponse, error) {
	var out appwire.SessionStopResponse
	if err := request.Validate(); err != nil {
		return out, err
	}
	if request.Job == nil && request.OwnedDelegate == nil {
		return out, appwire.InvalidParams("job or owned_delegate mode required")
	}
	ref := ""
	if request.Job != nil {
		ref = request.Job.Ref
	} else {
		ref = request.OwnedDelegate.Ref
	}
	summary, err := readSessionActivity(ctx, cfg, sources, ref, func(source appsource.Source) (appwire.SessionActivitySummary, error) {
		return source.ThreadActivityRead(ctx, appwire.SessionActivityReadParams{Ref: ref})
	}, func(entry hubcore.PastEntry) (appwire.SessionActivitySummary, error) {
		// A delegate thread has no daemon entry of its own, so its live view
		// resolves through the past index; its saved state still reports the
		// owning ancestry. The dispatch below requires a live root daemon, so
		// a genuinely dead tree still refuses there.
		params := appwire.SessionActivityReadParams{Ref: appwire.Ref{SourceID: appwire.LocalSourceID, ThreadID: entry.Row().ID}.String()}
		return agent.LoadSessionActivitySummary(ctx, entry.StateDir, entry.Row().ID, params)
	})
	if err != nil {
		return out, err
	}
	if !summary.Context.AncestryKnown || summary.Context.RootRef == "" {
		return out, appwire.Unavailable("job stop owner ancestry unavailable")
	}
	addressed, err := appwire.ParseRef(ref)
	if err != nil {
		return out, appwire.InvalidParams(err.Error())
	}
	root, err := appwire.ParseRef(summary.Context.RootRef)
	if err != nil {
		return out, appwire.Unavailable("job stop root is invalid")
	}
	// A remote source reports local: refs from its host; retain the selected
	// source namespace when forwarding to the owner of this addressed ref.
	root.SourceID = addressed.SourceID
	ownerRef := root.String()
	allowed := projectTargets(ctx)
	if allowed != nil {
		if _, err := checkProjectStop(ctx, sources, allowed, ref, summary.Context, request); err != nil {
			return out, err
		}
	}
	if request.OwnedDelegate != nil && summary.Context.DelegateID != "" && summary.Context.DelegateID != request.OwnedDelegate.DelegateID {
		return out, appwire.InvalidParams("delegateId does not match addressed descendant")
	}
	return withSessionActionOwnership(ctx, cfg, ownerRef, "", func() (appwire.SessionStopResponse, error) {
		if err := refreshDaemonRestartRequiredError(ctx, cfg, ownerRef, "", ""); err != nil {
			return out, err
		}
		source, err := sourceForThread(sources, ownerRef, "")
		if err != nil {
			return out, err
		}
		stopper, ok := source.(appsource.JobStopSource)
		if !ok {
			return out, appwire.Unavailable("this session's source cannot stop jobs")
		}
		// The daemon's job-stop owner requires the root ref as its mutation
		// target, but a peer hub re-validates the request against the session
		// its ref addresses: forwarding the root there makes a descendant-
		// owned job read as not owned by the addressed session, so a peer
		// control keeps the addressed ref instead.
		forwardRef := ownerRef
		if peer, peerControl := stopper.(appsource.PeerHubJobStopSource); peerControl && peer.StopsJobsThroughPeerControl() {
			forwardRef = ref
		}
		if request.Job != nil {
			job, err := source.JobGet(ctx, appwire.JobsGetParams{Ref: ownerRef, JobID: request.Job.JobID})
			if err != nil {
				return out, err
			}
			if allowed != nil && !managerJobAllowed(allowed, ref, job.Data) {
				return out, appwire.InvalidRequest("job owner is not confirmed in this project")
			}
			jobOwner, ownerErr := appwire.ParseRef(job.Data.OwnerRef)
			if ownerErr != nil || job.Data.JobID != request.Job.JobID || job.Data.OwnerSessionID != summary.Context.SessionID || jobOwner.ThreadID != summary.Context.SessionID || job.Data.Type != "shell" || job.Data.Terminal {
				return out, appwire.InvalidParams("job is not a live shell owned by the addressed session")
			}
			updatedJob := *request.Job
			updatedJob.Ref = forwardRef
			request.Job = &updatedJob
		} else {
			delegate := *request.OwnedDelegate
			delegate.Ref = forwardRef
			request.OwnedDelegate = &delegate
		}
		return stopper.StopJob(ctx, request)
	})
}

func clearThreadControl(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, p appwire.ThreadClearParams) (appwire.ThreadClearResponse, error) {
	if strings.TrimSpace(p.ClientMutationID) == "" {
		return appwire.ThreadClearResponse{}, appwire.InvalidParams("clientMutationId is required")
	}
	if strings.TrimSpace(p.ExpectedInstanceID) == "" {
		return appwire.ThreadClearResponse{}, appwire.InvalidParams("expectedInstanceId is required")
	}
	result, err := clearThreadWithResume(ctx, cfg, sources, p)
	err = adoptCallerMutationResult(&result.Receipt, err, p.ClientMutationID)
	if err == nil {
		// #5842: thread/clear must return the same project key as thread/list
		// and thread/read.
		result.Thread = annotateThreadProject(result.Thread)
		result.Thread = applyHubCapabilities(cfg, result.Thread)
	}
	return result, err
}

// setReasoningEffortControl applies a reasoning-effort change, resuming an
// exited session first and keeping a relay listening so the daemon's change
// frame reaches subscribed clients. No capability gate: there is no
// reasoning-effort thread capability, and the daemon/source already reject the
// call when it is unsupported (a non-evener source, or a daemon without the
// effort hook).
func setReasoningEffortControl(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, relays *hubRelay, params appwire.ThreadReasoningEffortSetParams) (appwire.EmptyResponse, error) {
	if err := ensureEffortRelay(ctx, cfg, relays, sources, params.Ref); err != nil {
		return appwire.EmptyResponse{}, err
	}
	once := func() (struct{}, error) {
		if err := refreshDaemonRestartRequiredError(ctx, cfg, params.Ref, "", ""); err != nil {
			return struct{}{}, err
		}
		source, err := sourceForThread(sources, params.Ref, "")
		if err != nil {
			return struct{}{}, err
		}
		return struct{}{}, source.SetThreadReasoningEffort(ctx, params)
	}
	afterResume := func(resumed appwire.ThreadResumeResponse) error {
		if relays == nil {
			return nil
		}
		return relays.startRelayForThread(ctx, resumed.Thread)
	}
	_, err := withSessionResume(ctx, cfg, sources, params.Ref, "", afterResume, once)
	return appwire.EmptyResponse{}, err
}

// ensureEffortRelay attaches the live relay before an effort set against an
// already-running session. A prior mutation may have resumed the session
// without attaching one (this set's own afterResume and the cold model/set
// fold both attach one; a bare withSessionResume caller such as goal/set does
// not), and the change
// frame reaches a subscriber only if a relay is listening when the daemon
// emits it. A cold session's read fails here; afterResume attaches the relay
// after the resume instead, and both paths are harmless when it already
// exists. Discovery is refreshed first: a daemon another caller just started
// may not be in the roster yet, and resolving before that catch-up makes the
// attach fail for a session that is already running.
func ensureEffortRelay(ctx context.Context, cfg hubcore.WebConfig, relays *hubRelay, sources *appsource.Registry, ref string) error {
	if relays == nil {
		return nil
	}
	if cfg.Roster != nil {
		// Best effort: a failed refresh leaves the resolution below to answer,
		// and the mutation's own attempt refreshes discovery again.
		_ = hubRosterRefresh(ctx, cfg.Roster)
	}
	source, err := sourceForThread(sources, ref, "")
	if err == nil {
		if _, prepErr := relays.prepareRelay(ctx, source, appwire.ThreadReadParams{Ref: ref, IncludeTurns: false}); prepErr != nil && !isSessionUnavailableError(prepErr) {
			// The change would apply without a listener for its frame, leaving every
			// subscribed footer stale. Refuse before touching the session instead.
			return prepErr
		}
	}
	// An unresolved source or an exited daemon both mean the session is cold
	// here: withSessionResume's afterResume hook attaches the relay.
	return nil
}

func drainQueueControl(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.TurnDrainAsSteerParams) (appwire.TurnDrainAsSteerResponse, error) {
	if err := validateAppWireInputItems(params.Input); err != nil {
		return appwire.TurnDrainAsSteerResponse{}, appwire.InvalidParams(err.Error())
	}
	if strings.TrimSpace(params.ClientMutationID) == "" {
		return appwire.TurnDrainAsSteerResponse{}, appwire.InvalidParams("clientMutationId is required")
	}
	resp, err := withDeletionTargetOwnership(ctx, cfg, params.Ref, "", params.ClientMutationID, func() (appwire.TurnDrainAsSteerResponse, error) {
		source, err := sourceForThread(sources, params.Ref, "")
		if err != nil {
			return appwire.TurnDrainAsSteerResponse{}, err
		}
		if err := ensureSkillInputSupported(ctx, source, params.Ref, "", params.Input); err != nil {
			return appwire.TurnDrainAsSteerResponse{}, err
		}
		return source.DrainAsSteer(ctx, params)
	})
	err = adoptCallerMutationResult(&resp.Receipt, err, params.ClientMutationID)
	return resp, err
}

func promoteQueuedControl(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.TurnPromoteQueuedAsSteerParams) (appwire.TurnPromoteQueuedAsSteerResponse, error) {
	if params.Index < 0 {
		return appwire.TurnPromoteQueuedAsSteerResponse{}, appwire.InvalidParams("index must be >= 0")
	}
	if strings.TrimSpace(params.ClientMutationID) == "" {
		return appwire.TurnPromoteQueuedAsSteerResponse{}, appwire.InvalidParams("clientMutationId is required")
	}
	if strings.TrimSpace(params.ExpectedEntryID) == "" {
		return appwire.TurnPromoteQueuedAsSteerResponse{}, appwire.InvalidParams("expectedEntryId is required")
	}
	resp, err := withDeletionTargetOwnership(ctx, cfg, params.Ref, "", params.ClientMutationID, func() (appwire.TurnPromoteQueuedAsSteerResponse, error) {
		source, err := sourceForThread(sources, params.Ref, "")
		if err != nil {
			return appwire.TurnPromoteQueuedAsSteerResponse{}, err
		}
		return source.PromoteQueuedAsSteer(ctx, params)
	})
	err = adoptCallerMutationResult(&resp.Receipt, err, params.ClientMutationID)
	return resp, err
}

func cancelQueuedControl(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.TurnCancelQueuedParams) (appwire.TurnCancelQueuedResponse, error) {
	if params.Index < 0 {
		return appwire.TurnCancelQueuedResponse{}, appwire.InvalidParams("index must be >= 0")
	}
	if strings.TrimSpace(params.ClientMutationID) == "" {
		return appwire.TurnCancelQueuedResponse{}, appwire.InvalidParams("clientMutationId is required")
	}
	if strings.TrimSpace(params.ExpectedEntryID) == "" {
		return appwire.TurnCancelQueuedResponse{}, appwire.InvalidParams("expectedEntryId is required")
	}
	resp, err := withDeletionTargetOwnership(ctx, cfg, params.Ref, "", params.ClientMutationID, func() (appwire.TurnCancelQueuedResponse, error) {
		source, err := sourceForThread(sources, params.Ref, "")
		if err != nil {
			return appwire.TurnCancelQueuedResponse{}, err
		}
		return source.CancelQueued(ctx, params)
	})
	err = adoptCallerMutationResult(&resp.Receipt, err, params.ClientMutationID)
	return resp, err
}

func interruptTurnControl(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error) {
	if strings.TrimSpace(params.ClientMutationID) == "" {
		return appwire.TurnInterruptResponse{}, appwire.InvalidParams("clientMutationId is required")
	}
	resp, err := withDeletionTargetOwnership(ctx, cfg, params.Ref, params.ThreadID, params.ClientMutationID, func() (appwire.TurnInterruptResponse, error) {
		source, err := sourceForThread(sources, params.Ref, params.ThreadID)
		if err != nil {
			return appwire.TurnInterruptResponse{}, err
		}
		return source.InterruptTurn(ctx, params)
	})
	err = adoptCallerMutationResult(&resp.Receipt, err, params.ClientMutationID)
	holdCrashRestartAfterStop(cfg, params.Ref, params.ThreadID, err)
	return resp, err
}

func stopDelegateControl(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.DelegateStopParams) (appwire.DelegateStopResponse, error) {
	return withSessionActionOwnership(ctx, cfg, params.Ref, params.ThreadID, func() (appwire.DelegateStopResponse, error) {
		if err := refreshDaemonRestartRequiredError(ctx, cfg, params.Ref, params.ThreadID, ""); err != nil {
			return appwire.DelegateStopResponse{}, err
		}
		source, err := sourceForThread(sources, params.Ref, params.ThreadID)
		if err != nil {
			return appwire.DelegateStopResponse{}, err
		}
		stopper, ok := source.(appsource.DelegateStopSource)
		if !ok {
			return appwire.DelegateStopResponse{}, appwire.Unavailable("this session's source cannot stop a subagent")
		}
		return stopper.StopDelegate(ctx, params)
	})
}

func (o *sessionOperations) resolveACPPermission(ctx context.Context, p appwire.ACPPermissionResolveParams) (appwire.EmptyResponse, error) {
	var out appwire.EmptyResponse
	if _, err := appwire.ParseRef(p.Ref); err != nil {
		return out, appwire.InvalidParams(err.Error())
	}
	return withSessionActionOwnership(ctx, o.cfg, p.Ref, "", func() (appwire.EmptyResponse, error) {
		if err := refreshDaemonRestartRequiredError(ctx, o.cfg, p.Ref, "", ""); err != nil {
			return out, err
		}
		source, err := sourceForThread(o.sources, p.Ref, "")
		if err != nil {
			return out, err
		}
		resolver, ok := source.(appsource.ACPPermissionSource)
		if !ok {
			return out, appwire.Unavailable("source cannot decide ACP permissions")
		}
		return out, resolver.ResolveACPPermission(ctx, p)
	})
}
