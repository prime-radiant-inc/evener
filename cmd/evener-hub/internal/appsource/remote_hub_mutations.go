package appsource

import (
	"context"
	"errors"

	"primeradiant.com/evener/appwire"
)

// mutationCall forwards one mutation over the current remote client, translates
// response refs, and maps a lost response to a mutation-outcome-unknown error.
//
// It mirrors LocalDaemonSource.withMutationClient for the shared-client case:
// a RemoteHubSource reuses one long-lived client per host, so there is no
// per-call dial or Initialize to run, and only the error mapping differs.
func (s *RemoteHubSource) mutationCall(ctx context.Context, method string, clientMutationID string, params any, out any) error {
	// A caller cancellation or deadline stays raw at every step, exactly as
	// LocalDaemonSource.withClientCallMapper leaves ctx.Err(): the caller's own
	// context ending is not host unavailability. On the request path this is
	// load-bearing — mapping it through would become MutationOutcomeUnknown
	// with an automatic retry, re-driving a mutation the caller abandoned.
	if err := ctx.Err(); err != nil {
		return err
	}
	client, err := s.resolveClient(ctx)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		// Resolving the client never dials; a failure here means the host has no
		// live channel and is reported as a SessionUnavailable the auto-resume
		// gate can act on, or the caller's own context ended. No request crossed
		// the wire, so the outcome is known. This is the connect mapper, matching
		// call (and it keeps a genuine caller cancellation raw).
		return s.mapConnectError(err)
	}
	if err := s.requestOn(ctx, client, method, params, out); err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		return s.remoteHubMutationCallError(clientMutationID, err)
	}
	return s.translateOut(client, out)
}

// PeerHubID is the ID the attached host's hub reports, or empty when no bridge
// to it is up.
func (s *RemoteHubSource) PeerHubID() string {
	if s.clientIfAttached == nil {
		return ""
	}
	client, ok := s.clientIfAttached(s.id)
	if !ok || client == nil {
		return ""
	}
	return client.PeerHubID()
}

// PeerHubKey is the verified instance public key of the attached host's hub,
// or empty when no verified bridge is up.
func (s *RemoteHubSource) PeerHubKey() string {
	if s.clientIfAttached == nil {
		return ""
	}
	client, ok := s.clientIfAttached(s.id)
	if !ok || client == nil {
		return ""
	}
	return client.PeerHubKey()
}

// InvokePeer asks the host's hub for its sessions, or hands it a message for
// one. Its refs stay in the host's namespace.
func (s *RemoteHubSource) InvokePeer(ctx context.Context, request appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	var out appwire.SessionOperationResponse
	id := ""
	if request.Message != nil {
		id = request.Message.ClientMutationID
	}
	client, err := s.resolveClient(ctx)
	if err != nil {
		if wire, ok := errors.AsType[appwire.WireError](err); ok {
			return out, wire.NotAccepted(id)
		}
		return out, err
	}
	if err := s.requestOn(ctx, client, appwire.MethodHubSessionToolsPeer, request, &out); err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return out, cerr
		}
		return out, s.remoteHubMutationCallError(id, err)
	}
	return out, nil
}

// remoteHubMutationCallError reports a lost mutation response as outcome
// unknown with automatic replay. A delivered WireError is a semantic verdict,
// regardless of whether its Data is typed or decoded JSON. Classify that
// provenance before mapCallError replaces a transport failure with an ordinary
// SessionUnavailable WireError.
func (s *RemoteHubSource) remoteHubMutationCallError(clientMutationID string, err error) error {
	return s.remoteHubMutationError(clientMutationID, err, false)
}

// remoteHubMutationError maps a post-send mutation failure through
// remoteHubMutationCallError's classification. Keyed StartThread passes
// deadlineAsLoss=true because the controller wraps the forward in a forwarding
// deadline after admission; once the request is on the wire, hitting that
// deadline leaves the remote outcome unknown.
func (s *RemoteHubSource) remoteHubMutationError(clientMutationID string, err error, deadlineAsLoss bool) error {
	if _, delivered := errors.AsType[appwire.WireError](err); delivered && !appwire.IsTransportFailure(err) {
		return err
	}
	var mapped error
	if deadlineAsLoss && errors.Is(err, context.DeadlineExceeded) {
		mapped = s.transportUnavailable(err)
	} else {
		mapped = s.mapCallError(err)
	}
	wire, ok := errors.AsType[appwire.WireError](mapped)
	if !ok || wire.Code != appwire.CodeUnavailable {
		return mapped
	}
	return mutationOutcomeUnknown("mutation outcome is unknown after remote hub response loss", clientMutationID, appwire.RetryDispositionAutomatic)
}

// remoteForwardVoid sends one non-mutation RPC to the remote hub. remote is the
// caller's copy of its params and ref points at that copy's Ref field: the ref
// is rewritten in place to the remote hub's own spelling before the call.
func remoteForwardVoid[P any](ctx context.Context, s *RemoteHubSource, method string, remote *P, ref *string) error {
	translated, err := s.toRemoteRef(*ref, "")
	if err != nil {
		return err
	}
	*ref = translated.String()
	return s.call(ctx, method, *remote, nil)
}

// remoteForward is remoteForwardVoid for an RPC that returns a result.
func remoteForward[R, P any](ctx context.Context, s *RemoteHubSource, method string, remote *P, ref *string) (R, error) {
	var out, zero R
	translated, err := s.toRemoteRef(*ref, "")
	if err != nil {
		return out, err
	}
	*ref = translated.String()
	if err := s.call(ctx, method, *remote, &out); err != nil {
		return zero, err
	}
	return out, nil
}

// remoteForwardMutation is remoteForward for a mutation: a lost response is
// reported against clientMutationID.
func remoteForwardMutation[R, P any](ctx context.Context, s *RemoteHubSource, method, clientMutationID string, remote *P, ref *string) (R, error) {
	var out, zero R
	translated, err := s.toRemoteRef(*ref, "")
	if err != nil {
		return out, err
	}
	*ref = translated.String()
	if err := s.mutationCall(ctx, method, clientMutationID, *remote, &out); err != nil {
		return zero, err
	}
	return out, nil
}

type remoteNotSentError struct {
	wire  appwire.WireError
	cause error
}

func (e remoteNotSentError) Error() string   { return e.wire.Error() }
func (e remoteNotSentError) Unwrap() []error { return []error{e.wire, e.cause} }

// The controller consumes Source. Runtime selection belongs to the destination.
func (s *RemoteHubSource) StartThread(ctx context.Context, params appwire.ThreadStartParams) (appwire.ThreadStartResponse, error) {
	remote := params
	remote.Source = ""
	if remote.Harness == "" {
		remote.Harness = "evener"
	}
	if params.ClientMutationID == "" {
		var out appwire.ThreadStartResponse
		if err := s.call(ctx, appwire.MethodThreadStart, remote, &out); err != nil {
			return appwire.ThreadStartResponse{}, s.fromRemoteThreadStartError(err)
		}
		return out, nil
	}

	id := params.ClientMutationID
	client, err := s.resolveClient(ctx)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return appwire.ThreadStartResponse{}, cerr
		}
		mapped := s.mapConnectError(err)
		if wire, ok := errors.AsType[appwire.WireError](mapped); ok {
			return appwire.ThreadStartResponse{}, wire.NotAccepted(id)
		}
		return appwire.ThreadStartResponse{}, mapped
	}
	if !client.Features().ThreadStartIdempotency {
		return appwire.ThreadStartResponse{}, appwire.InvalidParams("remote hub does not support idempotent thread/start").NotAccepted(id)
	}
	var out appwire.ThreadStartResponse
	if err := s.requestOn(ctx, client, appwire.MethodThreadStart, remote, &out); err != nil {
		if _, notSent := errors.AsType[appwire.RequestNotSentError](err); notSent {
			return appwire.ThreadStartResponse{}, remoteNotSentError{
				wire:  appwire.Unavailable(err.Error()).NotAccepted(id),
				cause: err,
			}
		}
		if cerr := ctx.Err(); errors.Is(cerr, context.Canceled) {
			return appwire.ThreadStartResponse{}, cerr
		}
		return appwire.ThreadStartResponse{}, s.fromRemoteThreadStartError(s.remoteHubMutationError(id, err, true))
	}
	if err := s.translateOut(client, &out); err != nil {
		return appwire.ThreadStartResponse{}, err
	}
	return out, nil
}

func (s *RemoteHubSource) ResumeThread(ctx context.Context, params appwire.ThreadResumeParams) (appwire.ThreadResumeResponse, error) {
	remote := params
	return remoteForward[appwire.ThreadResumeResponse](ctx, s, appwire.MethodThreadResume, &remote, &remote.Ref)
}

func (s *RemoteHubSource) ForkThread(ctx context.Context, params appwire.ThreadForkParams) (appwire.ThreadForkResponse, error) {
	remote := params
	if params.ClientMutationID != "" {
		client, err := s.resolveClient(ctx)
		if err != nil {
			if cerr := ctx.Err(); cerr != nil {
				return appwire.ThreadForkResponse{}, cerr
			}
			// Not marked as not accepted: an earlier attempt under this ID may
			// have reached the host, so the caller must keep the ID.
			return appwire.ThreadForkResponse{}, s.mapConnectError(err)
		}
		if client.Features().ThreadForkIdempotency {
			return remoteForwardMutation[appwire.ThreadForkResponse](ctx, s, appwire.MethodThreadFork, params.ClientMutationID, &remote, &remote.Ref)
		}
		// A hub that does not know the field may refuse the whole request over it.
		remote.ClientMutationID = ""
	}
	return remoteForward[appwire.ThreadForkResponse](ctx, s, appwire.MethodThreadFork, &remote, &remote.Ref)
}

func (s *RemoteHubSource) StartTurn(ctx context.Context, params appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
	ref, err := s.toRemoteRef(params.Ref, params.ThreadID)
	if err != nil {
		return appwire.TurnStartResponse{}, err
	}
	remote := params
	remote.Ref = ref.String()
	var out appwire.TurnStartResponse
	if err := s.mutationCall(ctx, appwire.MethodTurnStart, params.ClientMutationID, remote, &out); err != nil {
		return appwire.TurnStartResponse{}, err
	}
	return out, nil
}

func (s *RemoteHubSource) SteerTurn(ctx context.Context, params appwire.TurnSteerParams) (appwire.TurnSteerResponse, error) {
	ref, err := s.toRemoteRef(params.Ref, params.ThreadID)
	if err != nil {
		return appwire.TurnSteerResponse{}, err
	}
	remote := params
	remote.Ref = ref.String()
	var out appwire.TurnSteerResponse
	if err := s.mutationCall(ctx, appwire.MethodTurnSteer, params.ClientMutationID, remote, &out); err != nil {
		return appwire.TurnSteerResponse{}, err
	}
	return out, nil
}

func (s *RemoteHubSource) ResolveSandboxEscalation(ctx context.Context, params appwire.SandboxEscalationResolveParams) error {
	ref, err := s.toRemoteRef(params.Ref, params.ThreadID)
	if err != nil {
		return err
	}
	remote := params
	remote.Ref = ref.String()
	return s.call(ctx, appwire.MethodEvenerSandboxEscalationResolve, remote, nil)
}

// StopDelegate forwards evener/delegate/stop to the host hub that owns the
// root, which relays it to the root's daemon.
func (s *RemoteHubSource) StopDelegate(ctx context.Context, params appwire.DelegateStopParams) (appwire.DelegateStopResponse, error) {
	ref, err := s.toRemoteRef(params.Ref, params.ThreadID)
	if err != nil {
		return appwire.DelegateStopResponse{}, err
	}
	remote := params
	remote.Ref = ref.String()
	var out appwire.DelegateStopResponse
	err = s.call(ctx, appwire.MethodEvenerDelegateStop, remote, &out)
	return out, err
}

// MutationStatus forwards a reconnect settlement query to the peer hub, which
// answers from its own daemon or saved journal. The ref is translated into the
// remote namespace like every other forwarded read.
func (s *RemoteHubSource) MutationStatus(ctx context.Context, params appwire.MutationStatusParams) (appwire.MutationStatusResponse, error) {
	ref, err := s.toRemoteRef(params.Ref, params.ThreadID)
	if err != nil {
		return appwire.MutationStatusResponse{}, err
	}
	remote := params
	remote.Ref = ref.String()
	// Preserve the caller's ThreadID, empty included: the remote hub resolves a
	// non-empty ThreadID in preference to the ref, and the translated ref's
	// suffix is this hub's routing key — possibly the pre-Clear session once an
	// identity replacement moved the live thread ID. An empty ThreadID lets the
	// remote resolve the ref, which is stable-aware.
	remote.ThreadID = params.ThreadID
	var out appwire.MutationStatusResponse
	err = s.call(ctx, appwire.MethodEvenerMutationStatus, remote, &out)
	return out, err
}

func (s *RemoteHubSource) StopJob(ctx context.Context, request appwire.SessionStopRequest) (appwire.SessionStopResponse, error) {
	ref := ""
	if request.Job != nil {
		ref = request.Job.Ref
	} else if request.OwnedDelegate != nil {
		ref = request.OwnedDelegate.Ref
	}
	remoteRef, err := s.toRemoteRef(ref, "")
	if err != nil {
		return appwire.SessionStopResponse{}, err
	}
	if request.Job != nil {
		remoteJob := *request.Job
		remoteJob.Ref = remoteRef.String()
		request.Job = &remoteJob
	} else if request.OwnedDelegate != nil {
		remoteDelegate := *request.OwnedDelegate
		remoteDelegate.Ref = remoteRef.String()
		request.OwnedDelegate = &remoteDelegate
	}
	var out appwire.SessionStopResponse
	err = s.call(ctx, appwire.MethodEvenerJobsStop, request, &out)
	return out, err
}

// StopsJobsThroughPeerControl reports that StopJob forwards into the peer
// hub's session control, which re-validates the request against the session
// its ref addresses.
func (s *RemoteHubSource) StopsJobsThroughPeerControl() bool { return true }

func (s *RemoteHubSource) InterruptTurn(ctx context.Context, params appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error) {
	ref, err := s.toRemoteRef(params.Ref, params.ThreadID)
	if err != nil {
		return appwire.TurnInterruptResponse{}, err
	}
	remote := params
	remote.Ref = ref.String()
	var out appwire.TurnInterruptResponse
	if err := s.mutationCall(ctx, appwire.MethodTurnInterrupt, params.ClientMutationID, remote, &out); err != nil {
		return appwire.TurnInterruptResponse{}, err
	}
	return out, nil
}

func (s *RemoteHubSource) QueueTurn(ctx context.Context, params appwire.TurnQueueParams) (appwire.TurnQueueResponse, error) {
	remote := params
	return remoteForwardMutation[appwire.TurnQueueResponse](ctx, s, appwire.MethodTurnQueue, params.ClientMutationID, &remote, &remote.Ref)
}

func (s *RemoteHubSource) DrainAsSteer(ctx context.Context, params appwire.TurnDrainAsSteerParams) (appwire.TurnDrainAsSteerResponse, error) {
	remote := params
	return remoteForwardMutation[appwire.TurnDrainAsSteerResponse](ctx, s, appwire.MethodTurnDrainAsSteer, params.ClientMutationID, &remote, &remote.Ref)
}

func (s *RemoteHubSource) PromoteQueuedAsSteer(ctx context.Context, params appwire.TurnPromoteQueuedAsSteerParams) (appwire.TurnPromoteQueuedAsSteerResponse, error) {
	remote := params
	return remoteForwardMutation[appwire.TurnPromoteQueuedAsSteerResponse](ctx, s, appwire.MethodTurnPromoteQueuedAsSteer, params.ClientMutationID, &remote, &remote.Ref)
}

func (s *RemoteHubSource) CancelQueued(ctx context.Context, params appwire.TurnCancelQueuedParams) (appwire.TurnCancelQueuedResponse, error) {
	remote := params
	return remoteForwardMutation[appwire.TurnCancelQueuedResponse](ctx, s, appwire.MethodTurnCancelQueued, params.ClientMutationID, &remote, &remote.Ref)
}

func (s *RemoteHubSource) CompactThread(ctx context.Context, params appwire.ThreadCompactStartParams) error {
	remote := params
	return remoteForwardVoid(ctx, s, appwire.MethodThreadCompactStart, &remote, &remote.Ref)
}

func (s *RemoteHubSource) ShutdownThread(ctx context.Context, params appwire.ThreadShutdownParams) error {
	remote := params
	return remoteForwardVoid(ctx, s, appwire.MethodThreadShutdown, &remote, &remote.Ref)
}

// ForceStopThread forwards evener/thread/forceStop with the ref translated into
// this remote hub's own "local:" spelling, so the force-stop reaches the hub
// that owns the daemon process (component 07, §"Dedicated ref-translating
// dispatch (evener/thread/forceStop)"). It is deliberately outside the
// evener/host/request allow-list.
func (s *RemoteHubSource) ForceStopThread(ctx context.Context, params appwire.ThreadForceStopParams) error {
	remote := params
	return remoteForwardVoid(ctx, s, appwire.MethodEvenerThreadForceStop, &remote, &remote.Ref)
}

func (s *RemoteHubSource) SetThreadModel(ctx context.Context, params appwire.ThreadModelSetParams) error {
	remote := params
	return remoteForwardVoid(ctx, s, appwire.MethodThreadModelSet, &remote, &remote.Ref)
}

func (s *RemoteHubSource) SetThreadReasoningEffort(ctx context.Context, params appwire.ThreadReasoningEffortSetParams) error {
	remote := params
	return remoteForwardVoid(ctx, s, appwire.MethodThreadReasoningEffortSet, &remote, &remote.Ref)
}

func (s *RemoteHubSource) SetThreadVisionModel(ctx context.Context, params appwire.ThreadVisionModelSetParams) error {
	remote := params
	return remoteForwardVoid(ctx, s, appwire.MethodThreadVisionModelSet, &remote, &remote.Ref)
}

func (s *RemoteHubSource) SetThreadName(ctx context.Context, params appwire.ThreadNameSetParams) error {
	remote := params
	return remoteForwardVoid(ctx, s, appwire.MethodEvenerThreadNameSet, &remote, &remote.Ref)
}

func (s *RemoteHubSource) GoalSet(ctx context.Context, params appwire.GoalSetParams) (appwire.GoalSetResponse, error) {
	remote := params
	return remoteForward[appwire.GoalSetResponse](ctx, s, appwire.MethodGoalSet, &remote, &remote.Ref)
}

func (s *RemoteHubSource) NotesHumanSet(ctx context.Context, params appwire.NotesHumanSetParams) (appwire.NotesHumanSetResponse, error) {
	remote := params
	return remoteForwardMutation[appwire.NotesHumanSetResponse](ctx, s, appwire.MethodNotesHumanSet, params.ClientMutationID, &remote, &remote.Ref)
}

func (s *RemoteHubSource) UrlsRemove(ctx context.Context, params appwire.UrlsRemoveParams) (appwire.UrlsRemoveResponse, error) {
	remote := params
	return remoteForwardMutation[appwire.UrlsRemoveResponse](ctx, s, appwire.MethodUrlsRemove, params.ClientMutationID, &remote, &remote.Ref)
}

func (s *RemoteHubSource) ClearThread(ctx context.Context, params appwire.ThreadClearParams) (appwire.ThreadClearResponse, error) {
	remote := params
	return remoteForwardMutation[appwire.ThreadClearResponse](ctx, s, appwire.MethodThreadClear, params.ClientMutationID, &remote, &remote.Ref)
}

func (s *RemoteHubSource) ListTasks(ctx context.Context, params appwire.TaskListParams) (appwire.TaskListResponse, error) {
	remote := params
	return remoteForward[appwire.TaskListResponse](ctx, s, appwire.MethodEvenerTasksList, &remote, &remote.Ref)
}

func (s *RemoteHubSource) ListJobs(ctx context.Context, params appwire.JobsListParams) (appwire.JobsListResponse, error) {
	remote := params
	return remoteForward[appwire.JobsListResponse](ctx, s, appwire.MethodEvenerJobsList, &remote, &remote.Ref)
}

func (s *RemoteHubSource) JobOutput(ctx context.Context, params appwire.JobsOutputParams) (appwire.JobsOutputResponse, error) {
	remote := params
	return remoteForward[appwire.JobsOutputResponse](ctx, s, appwire.MethodEvenerJobsOutput, &remote, &remote.Ref)
}

func (s *RemoteHubSource) JobGet(ctx context.Context, params appwire.JobsGetParams) (appwire.JobsGetResponse, error) {
	remote := params
	return remoteForward[appwire.JobsGetResponse](ctx, s, appwire.MethodEvenerJobsGet, &remote, &remote.Ref)
}
