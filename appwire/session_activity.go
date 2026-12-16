package appwire

import "encoding/json"

// SessionActivityScope selects logical owners within the addressed delegate graph.
type SessionActivityScope string

const (
	SessionActivityScopeSession SessionActivityScope = "session"
	SessionActivityScopeSubtree SessionActivityScope = "subtree"
)

// SessionActivityResource identifies one independently refreshed activity read.
type SessionActivityResource string

const (
	SessionActivityResourceSummary   SessionActivityResource = "summary"
	SessionActivityResourceDelegates SessionActivityResource = "delegates"
	SessionActivityResourceJobs      SessionActivityResource = "jobs"
	SessionActivityResourceWatches   SessionActivityResource = "watches"
)

// SessionActivityReadParams addresses a session explicitly. An omitted scope
// selects session ownership; it never makes an omitted ref select a root.
type SessionActivityReadParams struct {
	Ref   string               `json:"ref"`
	Scope SessionActivityScope `json:"scope,omitempty"`
}

// SessionActivityListParams selects a bounded page within one activity resource.
// Limit defaults to 50 and is capped at 200. Cursor is opaque and scope-bound.
type SessionActivityListParams struct {
	Ref    string               `json:"ref"`
	Scope  SessionActivityScope `json:"scope,omitempty"`
	Cursor string               `json:"cursor,omitempty"`
	Limit  int                  `json:"limit,omitempty"`
}

// SessionActivityAncestor provides breadcrumbs without reading sibling activity.
type SessionActivityAncestor struct {
	Ref          string `json:"ref"`
	SessionID    string `json:"sessionId"`
	DelegateID   string `json:"delegateId,omitempty"`
	DelegateName string `json:"delegateName,omitempty"`
	Title        string `json:"title"`
}

// SessionActivityContext separates the routing alias from the resolved session
// identity. Epoch identifies the read source incarnation, not its recency.
type SessionActivityContext struct {
	Ref          string                    `json:"ref"`
	SessionID    string                    `json:"sessionId"`
	RootRef      string                    `json:"rootRef"`
	ParentRef    string                    `json:"parentRef,omitempty"`
	DelegateID   string                    `json:"delegateId,omitempty"`
	DelegateName string                    `json:"delegateName,omitempty"`
	Ancestors    []SessionActivityAncestor `json:"ancestors"`
	// AncestryKnown distinguishes proven root/lineage from bounded retained index progress.
	AncestryKnown bool   `json:"ancestryKnown"`
	Epoch         string `json:"epoch"`
	Availability  string `json:"availability"` // live | retained
	// ReportPreview is a per-response capability, authored by the producer that
	// built the rows: true when this source pushes the bounded report preview on
	// evener/delegate/updated, so a client may merge a settled report without
	// re-reading the collection. An older producer omits it, and the client keeps
	// the read. It is deliberately not on appwire.FeatureSet, which is the
	// client-facing connection's own hardcoded constant and says nothing about a
	// remote or local source's capabilities.
	ReportPreview bool `json:"reportPreview,omitempty"`
}

// SessionActivityCounts describes all retained data in the declared scope,
// independently of downloaded pages. Numeric fields make no claim when Known is false.
type SessionActivityCounts struct {
	Known     bool `json:"known"`
	Total     int  `json:"total"`
	Active    int  `json:"active"`
	Failed    int  `json:"failed"`
	Completed int  `json:"completed"`
}

type SessionActivitySummary struct {
	// Issues identify unavailable physical sources; healthy counts retain authority.
	Issues []SessionActivityIssue `json:"issues,omitempty"`
	// RefreshPending means established source evidence is catching up within
	// the bounded read budget. Cold unknown counts do not request polling.
	RefreshPending bool                   `json:"refreshPending,omitempty"`
	Context        SessionActivityContext `json:"context"`
	Scope          SessionActivityScope   `json:"scope"`
	// Delegates counts a delegate as active while its run is open. For a root
	// read at scope subtree, Active is the Live row's SubagentTally.Running
	// and evener/activity/read's runningSubagents; scope session counts only
	// direct children.
	Delegates SessionActivityCounts `json:"delegates"`
	Jobs      SessionActivityCounts `json:"jobs"`
	Watches   SessionActivityCounts `json:"watches"`
	// ActiveDelegatePrefix counts scoped rows, newest first, through the
	// oldest active run. Zero means all settled; absent means unknown.
	ActiveDelegatePrefix *int `json:"activeDelegatePrefix,omitempty"`
}

// SessionActivityIssue makes unavailable branches and incomplete retained sources explicit.
type SessionActivityIssue struct {
	Ref  string `json:"ref"`
	Code string `json:"code"`
}

// SessionActivityPage distinguishes authoritative emptiness from an incomplete
// read. A scan may advance NextCursor without emitting rows.
type SessionActivityPage struct {
	NextCursor string                 `json:"nextCursor,omitempty"`
	Complete   bool                   `json:"complete"`
	Issues     []SessionActivityIssue `json:"issues"`
}

// SessionDelegate is a stable compact resource, independent of its activation
// jobs and child runtime. ChildRef addresses retained child history when available.
type SessionDelegate struct {
	// Name is the immutable caller display label, capped at 200 Unicode code points.
	// Unnamed descriptors omit it; delegate IDs and refs remain the addressing keys.
	Name string `json:"name,omitempty"`
	// RunGeneration identifies the current activation; zero means no run has started.
	RunGeneration uint64 `json:"runGeneration"`
	// ProjectionRevision is the same aggregate projection revision the
	// evener/delegate/updated frame carries. It is an ordering key (a read row
	// seeds the client's merge order), not display data.
	ProjectionRevision uint64 `json:"projectionRevision"`
	// ReportPreview is the settled current run's reported text, capped at 4096
	// Unicode code points including an ellipsis when truncated.
	ReportPreview          string `json:"reportPreview,omitempty"`
	ReportPreviewTruncated bool   `json:"reportPreviewTruncated,omitempty"`
	DelegateID             string `json:"delegateId"`
	OwnerRef               string `json:"ownerRef"`
	RootRef                string `json:"rootRef"`
	ChildRef               string `json:"childRef"`
	ParentDelegateID       string `json:"parentDelegateId,omitempty"`
	Description            string `json:"description"`
	Task                   string `json:"task"`
	Type                   string `json:"type"`
	Lifecycle              string `json:"lifecycle"`
	Phase                  string `json:"phase"`
	Status                 string `json:"status"`
	Outcome                string `json:"outcome,omitempty"`
	Reason                 string `json:"reason,omitempty"`
	Error                  string `json:"error,omitempty"`
	Terminal               bool   `json:"terminal"`
	Resumable              bool   `json:"resumable"`
	// NeedsAttention means the delegate has delivered input it has not consumed
	// yet, such as a question, a descendant report or a job completion. The
	// delegate processes it autonomously; it is not by itself a human question.
	NeedsAttention     bool   `json:"needsAttention,omitempty"`
	NotResumableReason string `json:"notResumableReason,omitempty"`
	Model              string `json:"model,omitempty"`
	ReasoningEffort    string `json:"reasoningEffort,omitempty"`
	RunStartedAt       string `json:"runStartedAt,omitempty"`
	RunEndedAt         string `json:"runEndedAt,omitempty"`
	LatestActivityAt   string `json:"latestActivityAt,omitempty"`
	// LatestIntent is the open generation's newest stated tool-call intent
	// ("Reading the board's row tests."), one line of at most MaxIntentRunes:
	// the controller's live value when non-empty, else the folded journal
	// value — the same join the pushed frame applies, so the read and the
	// frame agree for every row state. Absent from older daemons.
	LatestIntent string `json:"latestIntent,omitempty"`
	// DrainHeldByJobs is the fact the row could not state before: this
	// delegate's run is held open by its own finalization drain, waiting on
	// the managed shell counted below. It is what a reader needs to tell a
	// held delegate from one still working — a delegate mid-turn with the same
	// background shell is NOT held. Only the live read produces it, and it is
	// absent from a retained read or an older daemon, so a client never reads
	// an omission as "known free".
	DrainHeldByJobs bool `json:"drainHeldByJobs,omitempty"`
	// RunningJobCount is how many managed shell jobs the delegate's own child
	// session is running while that hold is set. Absent whenever the hold is,
	// so it phrases the wait and never reports a count on its own.
	RunningJobCount int `json:"runningJobCount,omitempty"`
	// OldestRunningJobStartedAt is the RFC3339Nano start of the oldest of those
	// jobs, so a row can say how long the wait has lasted. Empty whenever
	// RunningJobCount is absent.
	OldestRunningJobStartedAt string `json:"oldestRunningJobStartedAt,omitempty"`
	// DrainHeldBySubagents is the same hold for descendant open subagents: this
	// delegate's finalization drain is holding its run open on the delegates
	// counted below, so its stated intent is frozen for the whole wait. A
	// coordinator mid-turn with the same running children is NOT held. Like
	// DrainHeldByJobs only the live read produces it, so an omission never
	// reads as "known free".
	DrainHeldBySubagents bool `json:"drainHeldBySubagents,omitempty"`
	// RunningSubagentCount is how many descendant delegates are open while that
	// hold is set: the whole subtree the drain waits on, not just direct
	// children. Absent whenever the hold is, so it never reports a count alone.
	RunningSubagentCount int `json:"runningSubagentCount,omitempty"`
	// HoldSequence orders the whole hold against every other sample of the same
	// delegate's hold. The hold is a per-row fact whose samples can reach a
	// client out of order — a publisher that sampled before another can send
	// after it — and the projection revision cannot order them, because both
	// edges of the hold arrive at the revision the row already carries. This
	// counter is bumped at the source, under the controller lock, whenever the
	// sampled hold changes, so a receiver applies the highest sequence it has
	// seen and rejects a delayed sample. Absent when no sample ever differed.
	HoldSequence uint64               `json:"holdSequence,omitempty"`
	Usage        *EvenerUsage         `json:"usage,omitempty"`
	Worktree     *JobActivityWorktree `json:"worktree,omitempty"`
}

type SessionWatchState string

const (
	SessionWatchStateArmed   SessionWatchState = "armed"
	SessionWatchStateEnded   SessionWatchState = "ended"
	SessionWatchStateUnknown SessionWatchState = "unknown"
)

// SessionWatch belongs to its logical receiver even when a descendant manager
// observes the source. Unknown state means retained evidence cannot establish liveness.
type SessionWatch struct {
	OwnerRef string `json:"ownerRef"`
	// SourceRef identifies the physical source session whose manager owns the watch and target job.
	SourceRef   string            `json:"sourceRef"`
	ReceiverRef string            `json:"receiverRef"`
	State       SessionWatchState `json:"state"`
	Watch       EvenerWatchInfo   `json:"watch"`
}

type SessionDelegatesResponse struct {
	Context   SessionActivityContext `json:"context"`
	Scope     SessionActivityScope   `json:"scope"`
	Page      SessionActivityPage    `json:"page"`
	Delegates []SessionDelegate      `json:"delegates"`
}

// SessionJobsResponse contains shell jobs; output stays behind the bounded job output API.
type SessionJobsResponse struct {
	Context SessionActivityContext `json:"context"`
	Scope   SessionActivityScope   `json:"scope"`
	Page    SessionActivityPage    `json:"page"`
	Jobs    []JobActivityJob       `json:"jobs"`
}

type SessionWatchesResponse struct {
	Context SessionActivityContext `json:"context"`
	Scope   SessionActivityScope   `json:"scope"`
	Page    SessionActivityPage    `json:"page"`
	Watches []SessionWatch         `json:"watches"`
}

// SessionActivityChangedParams invalidates reads; it does not carry lifecycle
// state. ThreadID is the subscription identity; SessionID is the resolved session.
type SessionActivityChangedParams struct {
	ThreadID  string                    `json:"threadId"`
	Ref       string                    `json:"ref"`
	SessionID string                    `json:"sessionId"`
	Resources []SessionActivityResource `json:"resources"`
}

// MarshalJSON preserves the required arrays even when producers use zero values.
func (value SessionActivityContext) MarshalJSON() ([]byte, error) {
	type wire SessionActivityContext
	value.Ancestors = activityArray(value.Ancestors)
	return json.Marshal(wire(value))
}

func (value SessionActivityPage) MarshalJSON() ([]byte, error) {
	type wire SessionActivityPage
	value.Issues = activityArray(value.Issues)
	return json.Marshal(wire(value))
}

func (value SessionDelegatesResponse) MarshalJSON() ([]byte, error) {
	type wire SessionDelegatesResponse
	value.Delegates = activityArray(value.Delegates)
	return json.Marshal(wire(value))
}

func (value SessionJobsResponse) MarshalJSON() ([]byte, error) {
	type wire SessionJobsResponse
	value.Jobs = activityArray(value.Jobs)
	return json.Marshal(wire(value))
}

func (value SessionWatchesResponse) MarshalJSON() ([]byte, error) {
	type wire SessionWatchesResponse
	value.Watches = activityArray(value.Watches)
	return json.Marshal(wire(value))
}

func activityArray[T any](rows []T) []T {
	if rows == nil {
		return []T{}
	}
	return rows
}

func (value SessionActivityChangedParams) WithNotificationTarget(threadID, ref string) NotificationTargeted {
	value.ThreadID, value.Ref = threadID, ref
	return value
}
