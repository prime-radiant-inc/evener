package appwire

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"

	"primeradiant.com/evener/agent/provenance"
)

// ManagerView names the selected thread exactly as thread/read does, carrying
// the session's own start-time Manager property as its daemon projects it.
// ProjectManager restricts that authority. Neither bit is a hub-side setting.
type ManagerView struct {
	Ref            string `json:"ref"`
	InstanceID     string `json:"instanceId"`
	Manager        bool   `json:"manager,omitempty"`
	ProjectManager bool   `json:"projectManager,omitempty"`
}

const (
	MethodHubSessionToolsIdentify         = "evener/hub/session-tools/identify"
	MethodHubSessionToolsInput            = "evener/hub/session-tools/input"
	MethodHubSessionToolsPeer             = "evener/hub/session-tools/peer"
	MethodRuntimeSessionBind              = "evener/runtime/session/bind"
	MethodRuntimeSessionState             = "evener/runtime/session/state"
	MethodRuntimeSessionInvoke            = "evener/runtime/session/invoke"
	MethodRuntimeSessionWatch             = "evener/runtime/session/watch"
	MethodRuntimeSessionUnwatch           = "evener/runtime/session/unwatch"
	MethodRuntimeSessionCancel            = "evener/runtime/session/cancel"
	NotificationRuntimeSessionObservation = "evener/runtime/session/observation"
)

// SessionToolsPeerParams names the cooperating hub over an authenticated
// bridge connection. A hub token authenticates access to the host, not the
// peer's particular identity; HubID itself is nonsecret, and HubName is the
// display name the dialing hub reports, kept by the hub it dialed. PeerKey,
// Challenge, and Proof optionally prove that two bridges in opposite directions
// belong to the same running hub instance.
type SessionToolsPeerParams struct {
	HubID     string `json:"hubId"`
	HubName   string `json:"hubName,omitempty"`
	PeerKey   string `json:"peerKey,omitempty"`
	Challenge string `json:"challenge,omitempty"`
	Proof     string `json:"proof,omitempty"`
}

type SessionToolsPeerResponse struct {
	HubID     string `json:"hubId"`
	PeerKey   string `json:"peerKey,omitempty"`
	Challenge string `json:"challenge,omitempty"`
	Proof     string `json:"proof,omitempty"`
}

// SessionToolsInput carries one qualified mutation on the identified bridge.
// The sending hub admits its local Manager and supplies its ref and scope. The receiver
// qualifies that local ref with the connection's peer identity before recording
// attribution. Method is restricted to fixed input methods.
type SessionToolsInput struct {
	CallerRef      string          `json:"callerRef"`
	ProjectManager bool            `json:"projectManager,omitempty"`
	Method         string          `json:"method"`
	Params         json.RawMessage `json:"params"`
}

// SessionPeerSigner proves that two bridges in opposite directions belong to
// the same running hub instance.
type SessionPeerSigner interface {
	PeerPublicKey() string
	SignPeerChallenge(challenge, peerHubID, peerPublicKey, selfHubID string) string
	VerifyPeerProof(challenge, selfHubID, selfPublicKey, peerHubID, peerPublicKey, proof string) bool
}

// SessionHubClient is private runtime transport, never a launch option.
type SessionHubClient interface {
	State(context.Context) (ManagerView, error)
	Invoke(context.Context, SessionOperationRequest) (SessionOperationResponse, error)
	Watch(context.Context, SessionWatchRequest) (<-chan SessionWatchUpdate, error)
}

type SessionBinding struct {
	Ref        string `json:"ref"`
	InstanceID string `json:"instanceId"`
	HubID      string `json:"hubId"`
	BindingID  string `json:"bindingId"`
}

type SessionActor struct {
	Kind           string `json:"kind"`
	ManagerRef     string `json:"managerRef,omitempty"`
	ProjectManager bool   `json:"projectManager,omitempty"`
	AgentRef       string `json:"agentRef,omitempty"`
	AgentSessionID string `json:"agentSessionId,omitempty"`
}

// SessionActorProof is private hub-to-runtime transport metadata. No tool
// argument contains it; BindingID authenticates the target's live binding,
// while CallerRef labels the authenticated session that sent the input.
type SessionActorProof struct {
	BindingID string       `json:"bindingId"`
	CallerRef string       `json:"callerRef"`
	Actor     SessionActor `json:"actor"`
}

// SessionOperationRequest is closed. Future tasks add members only when their
// owner exists, rather than advertising reserved operations.
type SessionOperationRequest struct {
	Discover  *ThreadListParams       `json:"discover,omitempty"`
	Read      *ThreadReadParams       `json:"read,omitempty"`
	Turns     *ThreadTurnsListParams  `json:"turns,omitempty"`
	Fetch     *SessionFetchRequest    `json:"fetch,omitempty"`
	Activity  *SessionActivityRequest `json:"activity,omitempty"`
	Tasks     *SessionTasksRequest    `json:"tasks,omitempty"`
	Job       *JobsGetParams          `json:"job,omitempty"`
	JobOutput *JobsOutputParams       `json:"jobOutput,omitempty"`
	Models    *ModelListParams        `json:"models,omitempty"`
	Create    *ThreadStartParams      `json:"create,omitempty"`
	Start     *TurnStartParams        `json:"start,omitempty"`
	Queue     *TurnQueueParams        `json:"queue,omitempty"`
	Steer     *TurnSteerParams        `json:"steer,omitempty"`
	Control   *SessionControlRequest  `json:"control,omitempty"`
	Stop      *SessionStopRequest     `json:"stop,omitempty"`
	Schedule  *ScheduleRequest        `json:"schedule,omitempty"`
	Peers     *SessionPeersRequest    `json:"peers,omitempty"`
	Message   *SessionMessageRequest  `json:"message,omitempty"`
	Spawn     *SessionSpawnRequest    `json:"spawn,omitempty"`
	Projects  *ProjectRosterParams    `json:"projects,omitempty"`
	// WatchTargets rechecks queued observations on the bound runtime connection.
	WatchTargets []string `json:"watchTargets,omitempty"`
}

// SessionSpawnRequest starts an independent top-level session from a task.
// ClientMutationID is a runtime-generated idempotency key for this call.
type SessionSpawnRequest struct {
	Task             string `json:"task"`
	ClientMutationID string `json:"clientMutationId"`
}

// NormalizeSessionOperationRequest translates the one supported coarse
// Manager window selector into the exact item-type selector used by cursors.
func NormalizeSessionOperationRequest(request SessionOperationRequest) (SessionOperationRequest, error) {
	if request.Turns == nil || request.Turns.TurnWindow == nil || request.Turns.ThreadContentParams == (ThreadContentParams{}) {
		return request, nil
	}
	content, itemTypes, err := NormalizeWindowContent(request.Turns.TurnWindow, request.Turns.ThreadContentParams, request.Turns.ItemTypes)
	if err != nil {
		return SessionOperationRequest{}, err
	}
	turns := *request.Turns
	turns.ThreadContentParams, turns.ItemTypes = content, itemTypes
	request.Turns = &turns
	return request, nil
}

func (r SessionOperationRequest) Validate() error {
	if r.Start != nil && r.Start.ManagerProof != nil || r.Queue != nil && r.Queue.ManagerProof != nil || r.Steer != nil && r.Steer.ManagerProof != nil || r.Control != nil && (r.Control.Approval != nil && r.Control.Approval.ManagerProof != nil || r.Control.DrainQueue != nil && r.Control.DrainQueue.ManagerProof != nil || r.Control.PromoteQueued != nil && r.Control.PromoteQueued.ManagerProof != nil) {
		return InvalidParams("actor metadata is not a tool argument")
	}
	count := 0
	for _, present := range []bool{r.WatchTargets != nil, r.Discover != nil, r.Read != nil, r.Turns != nil, r.Fetch != nil, r.Activity != nil, r.Tasks != nil, r.Job != nil, r.JobOutput != nil, r.Models != nil, r.Create != nil, r.Start != nil, r.Queue != nil, r.Steer != nil, r.Control != nil, r.Stop != nil, r.Schedule != nil, r.Peers != nil, r.Message != nil, r.Spawn != nil, r.Projects != nil} {
		if present {
			count++
		}
	}
	if count != 1 {
		return InvalidParams("exactly one session operation is required")
	}
	if r.WatchTargets != nil {
		if len(r.WatchTargets) == 0 {
			return InvalidParams("watch targets are required")
		}
		for _, ref := range r.WatchTargets {
			if _, err := ParseRef(ref); err != nil {
				return InvalidParams(err.Error())
			}
		}
	}
	if r.Create != nil && len(r.Create.Input) != 0 {
		return InvalidParams("Manager creation must start an empty session")
	}
	if r.Control != nil {
		return r.Control.Validate()
	}
	if r.Stop != nil {
		return r.Stop.Validate()
	}
	if r.Schedule != nil {
		return r.Schedule.Validate()
	}
	if r.Spawn != nil {
		if strings.TrimSpace(r.Spawn.Task) == "" {
			return InvalidParams("task is required")
		}
		if r.Spawn.ClientMutationID == "" {
			return InvalidParams("clientMutationId is required")
		}
		if err := ValidateOptionalClientMutationID(r.Spawn.ClientMutationID); err != nil {
			return err
		}
	}
	if r.Read != nil {
		if r.Read.Subscribe || r.Read.IncludeTurns {
			return InvalidParams("status reads do not subscribe or include history")
		}
		if err := ValidateThreadReadParams(*r.Read); err != nil {
			return err
		}
	}
	if r.Turns != nil {
		if r.Turns.Ref == "" || r.Turns.ThreadID != "" || r.Turns.Before != nil || r.Turns.ItemsView != "" {
			return InvalidParams("Manager history requires a ref and cursor; local ranges are unsupported")
		}
		if r.Turns.TurnWindow == nil && r.Turns.ThreadContentParams != (ThreadContentParams{}) {
			return InvalidParams("legacy Manager history does not support content filters")
		}
		if _, err := NormalizeSessionOperationRequest(r); err != nil {
			return err
		}
		if err := ValidateThreadWindowParams(r.Turns.ThreadWindowParams, r.Turns.ItemLimit); err != nil {
			return err
		}
	}
	if r.Fetch != nil && (r.Fetch.Ref == "" || r.Fetch.FetchCursor == "") {
		return InvalidParams("fetch requires a ref and fetchCursor")
	}
	if r.Activity != nil {
		switch r.Activity.Resource {
		case SessionActivityResourceSummary, SessionActivityResourceDelegates, SessionActivityResourceJobs, SessionActivityResourceWatches:
		default:
			return InvalidParams("unknown activity resource")
		}
	}
	if r.Tasks != nil && (r.Tasks.Offset < 0 || r.Tasks.Limit < 0 || r.Tasks.Limit > 200 || r.Tasks.Offset > 0 && r.Tasks.Snapshot == "") {
		return InvalidParams("task paging requires a nonnegative offset, a page of at most 200, and a snapshot for continuation")
	}
	if r.Message != nil && r.Message.ToProject && r.Message.Ref != "" {
		return InvalidParams("a project message names no ref")
	}
	return nil
}

func (r *SessionOperationRequest) UnmarshalJSON(data []byte) error {
	type plain SessionOperationRequest
	var decoded plain
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&decoded); err != nil {
		return InvalidParams(err.Error())
	}
	*r = SessionOperationRequest(decoded)
	return r.Validate()
}

type SessionSource struct {
	ID    string             `json:"id"`
	State SessionSourceState `json:"state"`
}

type SessionSourceState string

const (
	SessionSourceAnswered          SessionSourceState = "answered"
	SessionSourceAttemptedFailed   SessionSourceState = "attempted-failed"
	SessionSourceNotSelected       SessionSourceState = "not-selected"
	SessionSourceSkippedUnattached SessionSourceState = "skipped-unattached"
)

// SessionActivityRequest selects one existing activity owner; cursor and scope
// pass unchanged to the owner's bounded list method.
type SessionActivityRequest struct {
	Ref      string                  `json:"ref"`
	Resource SessionActivityResource `json:"resource"`
	Scope    SessionActivityScope    `json:"scope,omitempty"`
	Cursor   string                  `json:"cursor,omitempty"`
	Limit    int                     `json:"limit,omitempty"`
}

type SessionActivityResponse struct {
	Summary   *SessionActivitySummary   `json:"summary,omitempty"`
	Delegates *SessionDelegatesResponse `json:"delegates,omitempty"`
	Jobs      *SessionJobsResponse      `json:"jobs,omitempty"`
	Watches   *SessionWatchesResponse   `json:"watches,omitempty"`
}

type SessionTasksRequest struct {
	Ref      string `json:"ref"`
	Offset   int    `json:"offset,omitempty"`
	Limit    int    `json:"limit,omitempty"`
	Snapshot string `json:"snapshot,omitempty"`
}

type SessionTasksResponse struct {
	Data       []Task `json:"data" appwire:"nullable"`
	Snapshot   string `json:"snapshot,omitempty"`
	NextOffset *int   `json:"nextOffset,omitempty"`
}

type SessionFetchRequest struct {
	Ref         string `json:"ref"`
	FetchCursor string `json:"fetchCursor"`
}

type SessionFetchResponse struct {
	Position    ThreadItemPosition `json:"position"`
	Version     uint64             `json:"version"`
	TotalLength uint64             `json:"totalLength"`
	Offset      uint64             `json:"offset"`
	Data        string             `json:"data"`
	FetchCursor string             `json:"fetchCursor,omitempty"`
}

// SessionTaskSnapshotChanged is a typed refusal, not an empty task page.
// Clients restart from offset zero when the full authoritative list changed.
func SessionTaskSnapshotChanged() WireError {
	return WireError{Code: CodeInvalidRequest, Message: "task snapshot changed; restart at offset 0", Data: struct {
		ErrorData
		Reason string `json:"reason"`
	}{ErrorData: ErrorData{EvenerErrorInfo: ErrorInvalidParams}, Reason: "snapshot_changed"}}
}

type SessionDiscovery struct {
	Threads ThreadListResponse `json:"threads"`
	Sources []SessionSource    `json:"sources"`
	BuiltAt int64              `json:"builtAt"`
}

type SessionOperationResponse struct {
	Actor     SessionActor                    `json:"actor"`
	Discover  *SessionDiscovery               `json:"discover,omitempty"`
	Read      *ThreadHistoryReadResponse      `json:"read,omitempty"`
	Turns     *ThreadHistoryTurnsListResponse `json:"turns,omitempty"`
	Fetch     *SessionFetchResponse           `json:"fetch,omitempty"`
	Activity  *SessionActivityResponse        `json:"activity,omitempty"`
	Tasks     *SessionTasksResponse           `json:"tasks,omitempty"`
	Job       *JobsGetResponse                `json:"job,omitempty"`
	JobOutput *JobsOutputResponse             `json:"jobOutput,omitempty"`
	Models    *ModelListResponse              `json:"models,omitempty"`
	Create    *ThreadStartResponse            `json:"create,omitempty"`
	Start     *TurnStartResponse              `json:"start,omitempty"`
	Queue     *TurnQueueResponse              `json:"queue,omitempty"`
	Steer     *TurnSteerResponse              `json:"steer,omitempty"`
	Control   *SessionControlResponse         `json:"control,omitempty"`
	Stop      *SessionStopResponse            `json:"stop,omitempty"`
	Schedule  *ScheduleResponse               `json:"schedule,omitempty"`
	Peers     *SessionPeersResponse           `json:"peers,omitempty"`
	Message   *SessionMessageResponse         `json:"message,omitempty"`
	Projects  *ProjectRosterResponse          `json:"projects,omitempty"`
	FollowUps []SessionStatusFollowUp         `json:"followUps,omitempty"`
	// WatchTargets contains only refs the caller can still observe.
	WatchTargets []string `json:"watchTargets,omitempty"`
}

// ProjectRosterParams asks a hub for its own projects and running sessions.
// Source is what the asking hub calls the answering one, as on a peers
// listing, so session refs arrive under it; Cursor resumes the sessions
// after a page.
type ProjectRosterParams struct {
	Source string `json:"source,omitempty"`
	Cursor string `json:"cursor,omitempty"`
}

// ProjectRosterProject is one project of the answering hub's own sessions,
// with its working directory and repository.
type ProjectRosterProject struct {
	Key        string `json:"key"`
	WorkingDir string `json:"workingDir,omitempty"`
	Repository string `json:"repository"`
}

// ProjectRosterResponse is a hub's answer. Projects ride the first page
// alone, since they are the same on every page; Sessions are one page of the
// running sessions, and NextCursor resumes them until it is empty.
type ProjectRosterResponse struct {
	Projects   []ProjectRosterProject `json:"projects"`
	Sessions   []SessionPeer          `json:"sessions"`
	NextCursor string                 `json:"nextCursor,omitempty"`
}

// SessionCallerScope names a caller's own project at one of its two rungs. Git
// names it by Repository when the project's tree row records one and the hub
// could read its tree. Otherwise Directory is the project's key, the value
// peer rows carry as projectKey, on the caller's Host, the source the
// caller's own session refs use.
type SessionCallerScope struct {
	Repository string `json:"repository,omitempty"`
	Directory  string `json:"directory,omitempty"`
	Host       string `json:"host,omitempty"`
}

// SessionControlRequest exposes only implemented, typed Manager controls.
type SessionControlRequest struct {
	Action          string                          `json:"action"`
	Approval        *SandboxEscalationResolveParams `json:"approval,omitempty"`
	Resume          *ThreadResumeParams             `json:"resume,omitempty"`
	Fork            *ThreadForkParams               `json:"fork,omitempty"`
	Clear           *ThreadClearParams              `json:"clear,omitempty"`
	Model           *ThreadModelSetParams           `json:"model,omitempty"`
	VisionModel     *ThreadVisionModelSetParams     `json:"vision_model,omitempty"`
	ReasoningEffort *ThreadReasoningEffortSetParams `json:"reasoning_effort,omitempty"`
	Compact         *ThreadCompactStartParams       `json:"compact,omitempty"`
	DrainQueue      *TurnDrainAsSteerParams         `json:"drain_queue,omitempty"`
	PromoteQueued   *TurnPromoteQueuedAsSteerParams `json:"promote_queued,omitempty"`
	CancelQueued    *TurnCancelQueuedParams         `json:"cancel_queued,omitempty"`
	Rename          *ThreadNameSetParams            `json:"rename,omitempty"`
	Goal            *GoalSetParams                  `json:"goal,omitempty"`
	HumanNotes      *NotesHumanSetParams            `json:"human_notes,omitempty"`
	RemoveURL       *UrlsRemoveParams               `json:"remove_url,omitempty"`
	Archive         *ArchiveParams                  `json:"archive,omitempty"`
	Delete          *SessionDeleteParams            `json:"delete,omitempty"`
	Pin             *SessionPinAssignParams         `json:"pin,omitempty"`
	Unpin           *SessionPinUnpinParams          `json:"unpin,omitempty"`
	Seen            *SessionSeenSetParams           `json:"seen,omitempty"`
}

func (r SessionControlRequest) Validate() error {
	matching := 0
	for action, present := range map[string]bool{
		"approval": r.Approval != nil, "resume": r.Resume != nil, "fork": r.Fork != nil,
		"clear": r.Clear != nil, "model": r.Model != nil, "vision_model": r.VisionModel != nil,
		"reasoning_effort": r.ReasoningEffort != nil, "compact": r.Compact != nil,
		"drain_queue": r.DrainQueue != nil, "promote_queued": r.PromoteQueued != nil,
		"cancel_queued": r.CancelQueued != nil, "rename": r.Rename != nil, "goal": r.Goal != nil,
		"human_notes": r.HumanNotes != nil, "remove_url": r.RemoveURL != nil,
		"archive": r.Archive != nil, "delete": r.Delete != nil, "pin": r.Pin != nil,
		"unpin": r.Unpin != nil, "seen": r.Seen != nil,
	} {
		if present {
			matching++
			if r.Action != action {
				return InvalidParams("session control payload does not match action")
			}
		}
	}
	if matching != 1 {
		return InvalidParams("exactly one matching session control payload is required")
	}
	if r.Archive != nil && r.Archive.Kind != ArchiveTargetSession {
		return InvalidParams("Manager archive controls sessions only")
	}
	return nil
}

func (r *SessionControlRequest) UnmarshalJSON(data []byte) error {
	type plain SessionControlRequest
	var decoded plain
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&decoded); err != nil {
		return InvalidParams(err.Error())
	}
	*r = SessionControlRequest(decoded)
	return r.Validate()
}

type SessionControlResponse struct {
	Result        EmptyResponse                     `json:"result"`
	Actor         SessionActor                      `json:"actor"`
	Resume        *ThreadResumeResponse             `json:"resume,omitempty"`
	Fork          *ThreadForkResponse               `json:"fork,omitempty"`
	Clear         *ThreadClearResponse              `json:"clear,omitempty"`
	DrainQueue    *TurnDrainAsSteerResponse         `json:"drain_queue,omitempty"`
	PromoteQueued *TurnPromoteQueuedAsSteerResponse `json:"promote_queued,omitempty"`
	CancelQueued  *TurnCancelQueuedResponse         `json:"cancel_queued,omitempty"`
	Goal          *GoalSetResponse                  `json:"goal,omitempty"`
	HumanNotes    *NotesHumanSetResponse            `json:"human_notes,omitempty"`
	RemoveURL     *UrlsRemoveResponse               `json:"remove_url,omitempty"`
	Archive       *ArchiveResponse                  `json:"archive,omitempty"`
	Delete        *SessionDeleteResponse            `json:"delete,omitempty"`
	Pin           *SessionPinAssignResponse         `json:"pin,omitempty"`
	Unpin         *SessionPinUnpinResponse          `json:"unpin,omitempty"`
	Seen          *SessionSeenSetResponse           `json:"seen,omitempty"`
}

// SessionJobStopParams names a shell job on an addressed session. The flag
// mirrors the human stopChildren owner: immediate children only, not grandchildren.
type SessionJobStopParams struct {
	Ref             string `json:"ref"`
	JobID           string `json:"jobId"`
	IncludeChildren bool   `json:"includeChildren,omitempty"`
	MaxWaitMS       int    `json:"maxWaitMs,omitempty"`
}

type SessionOwnedDelegateStopParams struct {
	Ref        string `json:"ref"`
	DelegateID string `json:"delegateId"`
	MaxWaitMS  int    `json:"maxWaitMs,omitempty"`
}

type SessionJobStopResponse struct {
	JobID   string `json:"jobId"`
	Status  string `json:"status"`
	Outcome string `json:"outcome"`
}

// SessionStopRequest keeps single-run delegate, recursive owned-delegate,
// and one-level shell-child stop as distinct typed controls.
type SessionStopRequest struct {
	Mode          string                          `json:"mode"`
	Interrupt     *TurnInterruptParams            `json:"interrupt,omitempty"`
	Delegate      *DelegateStopParams             `json:"delegate,omitempty"`
	OwnedDelegate *SessionOwnedDelegateStopParams `json:"owned_delegate,omitempty"`
	Job           *SessionJobStopParams           `json:"job,omitempty"`
	Shutdown      *ThreadShutdownParams           `json:"shutdown,omitempty"`
	ForceStop     *ThreadForceStopParams          `json:"force_stop,omitempty"`
}

func (r SessionStopRequest) Validate() error {
	count := 0
	for mode, present := range map[string]bool{"interrupt": r.Interrupt != nil, "delegate": r.Delegate != nil, "owned_delegate": r.OwnedDelegate != nil, "job": r.Job != nil, "shutdown": r.Shutdown != nil, "force_stop": r.ForceStop != nil} {
		if present {
			count++
			if r.Mode != mode {
				return InvalidParams("session stop payload does not match mode")
			}
		}
	}
	if count != 1 {
		return InvalidParams("exactly one matching session stop payload is required")
	}
	if r.Delegate != nil && !strings.HasPrefix(r.Delegate.DelegateID, "dlg_") {
		return InvalidParams("delegate stop requires a dlg_ target")
	}
	if r.OwnedDelegate != nil && (!strings.HasPrefix(r.OwnedDelegate.DelegateID, "dlg_") || r.OwnedDelegate.MaxWaitMS < 0) {
		return InvalidParams("owned delegate stop requires a dlg_ target and non-negative maxWaitMs")
	}
	if r.Job != nil && (!strings.HasPrefix(r.Job.JobID, "job_") || r.Job.MaxWaitMS < 0) {
		return InvalidParams("job stop requires a job_ target and non-negative maxWaitMs")
	}
	return nil
}

func (r *SessionStopRequest) UnmarshalJSON(data []byte) error {
	type plain SessionStopRequest
	var decoded plain
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&decoded); err != nil {
		return InvalidParams(err.Error())
	}
	*r = SessionStopRequest(decoded)
	return r.Validate()
}

type SessionStopResponse struct {
	Actor     SessionActor            `json:"actor"`
	Interrupt *TurnInterruptResponse  `json:"interrupt,omitempty"`
	Delegate  *DelegateStopResponse   `json:"delegate,omitempty"`
	Job       *SessionJobStopResponse `json:"job,omitempty"`
	Result    EmptyResponse           `json:"result"`
}

// SessionStatusFollowUp names the currently implemented status tool, not a
// reserved future control. Its arguments preserve the source-qualified ref.
type SessionStatusFollowUp struct {
	Tool      string                 `json:"tool"`
	Arguments SessionStatusArguments `json:"arguments"`
}

type SessionStatusArguments struct {
	Hub SessionStatusTarget `json:"hub"`
}
type SessionStatusTarget struct {
	ThreadWindowParams
	Ref         string                  `json:"ref"`
	Mode        string                  `json:"mode,omitempty"`
	Resource    SessionActivityResource `json:"resource,omitempty"`
	Scope       SessionActivityScope    `json:"scope,omitempty"`
	Cursor      string                  `json:"cursor,omitempty"`
	FetchCursor string                  `json:"fetchCursor,omitempty"`
	Limit       int                     `json:"limit,omitempty"`
	ItemLimit   int                     `json:"itemLimit,omitempty"`
	Offset      int                     `json:"offset,omitempty"`
	Snapshot    string                  `json:"snapshot,omitempty"`
	JobID       string                  `json:"jobId,omitempty"`
	BeforeBytes *int64                  `json:"beforeBytes,omitempty"`
	MaxBytes    int64                   `json:"maxBytes,omitempty"`
}

type SessionWatchRequest struct {
	Ref        string   `json:"ref,omitempty"`
	Scope      string   `json:"scope,omitempty"`
	Events     []string `json:"events,omitempty"`
	Completion bool     `json:"completion,omitempty"`
}

type SessionObservationMetadata struct {
	Ref             string   `json:"ref"`
	InstanceID      string   `json:"instanceId,omitempty"`
	GenerationID    string   `json:"generationId,omitempty"`
	TurnID          string   `json:"turnId,omitempty"`
	AnswerToTurnIDs []string `json:"answerToTurnIds,omitempty"`
	// ResolvedAskCalls carries admission's own per-call resolution evidence:
	// the exact ask_user calls (execution turn AND call id) this accepted
	// input's admission CAPTURED. It is the
	// captured set, not a record of which calls this reply cleared: two fenced
	// replies admitted against the same pending revision can carry the same
	// capture, and the first to settle is the one that clears those calls.
	// Do NOT read AnswerToTurnIDs as a turn-granular collapse of this list. It
	// is usually coarser - several calls in one execution share one link - but
	// it is not a superset: a fenced steer that captures an older ask plus an
	// ask in its own still-active execution records links only for the settled
	// executions, because admission will not link a turn to an execution that
	// is still running. A client that treated the links as authoritative would
	// discard a valid captured call. Match against these calls instead.
	// Absent on turns admitted before the evidence existed and on unfenced
	// whole-set answers, which carry no call list at all. A BOUNDED read may
	// omit this list as a unit while keeping AnswerToTurnIDs and
	// ResolvedAskLegacyCount, so a large capture cannot displace the reply.
	ResolvedAskCalls []PendingAskCall `json:"resolvedAskCalls,omitempty"`
	// ResolvedAskLegacyCount says admission's capture ALSO held this many
	// questions it could not name - the call-less population restored from
	// records that predate call ids.
	// ResolvedAskCalls cannot see them, so a client pairing a composed answer
	// line to a named call by header must treat a nonzero count as
	// unattributable: those questions' headers never reach the wire, and one of
	// them may share the header the line names. Absent when every captured
	// question is named. A bounded read KEEPS this count even when it omits
	// ResolvedAskCalls, because it is what makes the omission safe to see.
	ResolvedAskLegacyCount int                `json:"resolvedAskLegacyCount,omitempty"`
	EntryID                string             `json:"entryId,omitempty"`
	EndTurn                bool               `json:"endTurn,omitempty"`
	EndReason              string             `json:"endReason,omitempty"`
	TerminalAccepted       *bool              `json:"terminalAccepted,omitempty"`
	CausalKnown            bool               `json:"causalKnown"`
	Causal                 *provenance.Causal `json:"causal,omitempty"`
}

type SessionWatchUpdate struct {
	Snapshot     *ThreadReadResponse        `json:"snapshot,omitempty"`
	Roster       *SessionRosterUpdate       `json:"roster,omitempty"`
	Notification *Notification              `json:"notification,omitempty"`
	Event        string                     `json:"event,omitempty"`
	Metadata     SessionObservationMetadata `json:"metadata"`
}

type SessionRuntimeRequest struct {
	BindingID string                   `json:"bindingId"`
	Operation *SessionOperationRequest `json:"operation,omitempty"`
	Watch     *SessionWatchRequest     `json:"watch,omitempty"`
	WatchID   string                   `json:"watchId,omitempty"`
}

// SessionRuntimeCancel cancels only an in-flight reverse call on this binding.
// RequestID is its negative numeric wire ID, not an operation selector.
type SessionRuntimeCancel struct {
	BindingID string `json:"bindingId"`
	RequestID int64  `json:"requestId"`
}

type SessionRuntimeObservation struct {
	BindingID string              `json:"bindingId"`
	WatchID   string              `json:"watchId"`
	Update    *SessionWatchUpdate `json:"update,omitempty"`
	Ended     bool                `json:"ended,omitempty"`
}
