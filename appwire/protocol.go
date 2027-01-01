package appwire

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
)

// MethodScope records which evener binaries expose a request method.
type MethodScope string

const (
	// ScopeBoth: handled by both evener hub and the evener serve daemon.
	ScopeBoth MethodScope = "both"
	// ScopeHub: handled only by evener hub (auth, launch config, provider
	// instances, model listing — hub-mediated concerns).
	ScopeHub MethodScope = "hub"
	// ScopeDaemon: handled only by the evener serve daemon engine.
	ScopeDaemon MethodScope = "daemon"
	// ScopeConnection: handled by the connection itself on every server,
	// outside the method router (initialize, ping).
	ScopeConnection MethodScope = "connection"
	// ScopeUnimplemented: a defined method with a client stub but no server
	// handler on any router (reserved / not yet served).
	ScopeUnimplemented MethodScope = "unimplemented"
)

// Routed reports whether a scope corresponds to a method registered on a
// request router (so the catalog↔router cross-check applies). Connection-level
// and unimplemented methods are intentionally absent from the routers.
func (s MethodScope) Routed() bool {
	return s == ScopeBoth || s == ScopeHub || s == ScopeDaemon
}

// ConnectionMethodNames returns the wire names of connection-level methods
// (initialize, ping). These are part of the connection handshake rather than
// application routing, so the catalog↔router cross-check excludes them even
// though initialize is, as an implementation detail, registered on the router.
func ConnectionMethodNames() []string {
	var out []string
	for _, m := range Methods {
		if m.Scope == ScopeConnection {
			out = append(out, m.Name)
		}
	}
	return out
}

// CatalogMethodNames returns the wire names of catalog methods whose scope
// includes the given router scope (ScopeHub or ScopeDaemon) — i.e. those that
// must be registered on that binary's router. ScopeBoth methods are included
// for either. Connection-level and unimplemented methods are excluded.
func CatalogMethodNames(scope MethodScope) []string {
	var out []string
	for _, m := range Methods {
		if m.Scope == scope || m.Scope == ScopeBoth {
			out = append(out, m.Name)
		}
	}
	return out
}

// KnownWireName reports whether name is a wire name this catalog defines:
// any request method, any outbound notification, or the client's initialized
// handshake notification. Callers that must not echo client-controlled
// strings verbatim (log lines, advisories) use it to decide whether a name
// is one of ours.
func KnownWireName(name string) bool {
	return knownWireNames[name]
}

var knownWireNames = func() map[string]bool {
	names := make(map[string]bool, len(Methods)+len(Notifications)+1)
	for _, m := range Methods {
		names[m.Name] = true
	}
	for _, n := range Notifications {
		names[n.Name] = true
	}
	names[MethodInitialized] = true
	return names
}()

// MethodSpec is one request method in the AppWire catalog: the wire name, the
// Go param/result types (zero values, so the doc generator can reflect their
// JSON fields), the scope, and a one-line summary.
//
// Methods (below) is the single source of truth for the generated protocol
// reference (docs/appwire-protocol.md) and is cross-checked against the live
// hub and daemon routers in protocol_test.go, so the catalog cannot drift from
// what is actually wired.
type MethodSpec struct {
	Name    string
	Params  any
	Result  any
	Scope   MethodScope
	Summary string
}

// MethodResultArms is the union-result registration: one named Go struct per arm
// for the methods whose result is a union rather than a single struct, keyed by
// wire name. It sits beside Methods — whose positional entries stay shaped the
// way every other entry is — and the generators spell such a method's result as
// the union over its arm names, emitting each arm as its own type (deploy
// pipeline 08b §10). A name absent here has an ordinary single-struct result.
var MethodResultArms = map[string][]any{
	MethodEvenerHostPlan: {HostPlanPlanned{}, HostPlanNoToken{}},
	// Each method advertises only the arms it can return. Ambiguous belongs
	// to a keyless add; remove's committed arms carry RemovedRow.
	MethodEvenerHostAdd: {
		HostMutationCommitted{}, HostMutationTeardownFailure{},
		HostMutationCollisionDropped{}, HostMutationAmbiguous{},
	},
	MethodEvenerHostUpdate: {
		HostMutationCommitted{}, HostMutationTeardownFailure{}, HostMutationCollisionDropped{},
	},
	MethodEvenerHostRemove: {
		HostMutationCommittedRemoved{}, HostMutationTeardownFailureRemoved{}, HostMutationCollisionDropped{},
	},
	// teardown-retry's six declared arms: three outcomes crossed with both host
	// shapes (registry spec 08 §11).
	MethodEvenerHostTeardownRetry: {
		HostTeardownRetryCompleteLive{}, HostTeardownRetryCompleteRemoved{},
		HostTeardownRetryClearedLive{}, HostTeardownRetryClearedRemoved{},
		HostTeardownRetryFailedLive{}, HostTeardownRetryFailedRemoved{},
	},
}

// StringDiscriminators declares fixed JSON string fields on named result arms.
// SDK generators use these literals for narrowing, while producers use the same
// Go constants. Keys are JSON field names, not Go field names.
var StringDiscriminators = map[reflect.Type]map[string]string{
	reflect.TypeFor[HostPlanPlanned]():                    {"outcome": HostPlanOutcomePlanned},
	reflect.TypeFor[HostPlanNoToken]():                    {"outcome": HostPlanOutcomeNoToken},
	reflect.TypeFor[HostMutationCommitted]():              {"outcome": string(HostMutationOutcomeCommitted)},
	reflect.TypeFor[HostMutationCommittedRemoved]():       {"outcome": string(HostMutationOutcomeCommitted)},
	reflect.TypeFor[HostMutationTeardownFailure]():        {"outcome": string(HostMutationOutcomeTeardownFailure)},
	reflect.TypeFor[HostMutationTeardownFailureRemoved](): {"outcome": string(HostMutationOutcomeTeardownFailure)},
	reflect.TypeFor[HostMutationCollisionDropped]():       {"outcome": string(HostMutationOutcomeCollisionDropped)},
	reflect.TypeFor[HostMutationAmbiguous]():              {"outcome": string(HostMutationOutcomeAmbiguous)},
	reflect.TypeFor[HostTeardownRetryCompleteLive]():      {"outcome": HostTeardownOutcomeComplete, "hostKind": HostKindLive},
	reflect.TypeFor[HostTeardownRetryCompleteRemoved]():   {"outcome": HostTeardownOutcomeComplete, "hostKind": HostKindRemoved},
	reflect.TypeFor[HostTeardownRetryClearedLive]():       {"outcome": HostTeardownOutcomeCleared, "hostKind": HostKindLive},
	reflect.TypeFor[HostTeardownRetryClearedRemoved]():    {"outcome": HostTeardownOutcomeCleared, "hostKind": HostKindRemoved},
	reflect.TypeFor[HostTeardownRetryFailedLive]():        {"outcome": HostTeardownOutcomeFailed, "hostKind": HostKindLive},
	reflect.TypeFor[HostTeardownRetryFailedRemoved]():     {"outcome": HostTeardownOutcomeFailed, "hostKind": HostKindRemoved},
	reflect.TypeFor[HostTeardownRecoverResult]():          {"outcome": HostTeardownOutcomeRecovered},
}

// NotificationSpec is one server→client notification: the wire name, the Go
// payload type (zero value), and a one-line summary of when it fires.
type NotificationSpec struct {
	Name    string
	Payload any
	Summary string
}

// Methods is the AppWire request-method catalog. Order matches the Method*
// constants in types.go. Keep an entry here for every routed method; the
// cross-check tests (cmd/evener-hub, server) fail if a routed method is
// registered without a matching catalog entry or vice versa.
var Methods = []MethodSpec{
	{MethodInitialize, InitializeParams{}, InitializeResponse{}, ScopeConnection, "Handshake; must be the first request. Returns server info, protocol version, source ID, and feature set."},
	{MethodPing, EmptyParams{}, EmptyResponse{}, ScopeConnection, "Connection keepalive, answered directly before the initialize gate (the browser's app-level heartbeat)."},
	{MethodHubSessionToolsIdentify, SessionToolsPeerParams{}, SessionToolsPeerResponse{}, ScopeConnection, "Private peer identity exchange on an authenticated, negotiated hub bridge; a hub ID is not a credential."},
	{MethodRuntimeSessionBind, SessionBinding{}, SessionBinding{}, ScopeConnection, "Private authenticated hub-to-runtime binding, accepted only by explicitly installed daemon handlers after initialize."},
	{MethodRuntimeSessionState, SessionRuntimeRequest{}, ManagerView{}, ScopeConnection, "Private reverse request on a bound runtime connection, reads the session's own start-time Manager property."},
	{MethodRuntimeSessionInvoke, SessionRuntimeRequest{}, SessionOperationResponse{}, ScopeConnection, "Private reverse request on a current Manager binding for one typed discovery, read, create, input, control or stop operation."},
	{MethodRuntimeSessionWatch, SessionRuntimeRequest{}, EmptyResponse{}, ScopeConnection, "Private reverse request for a Manager observation lease through the Manager's bound hub and shared subscriptions for local or remote targets, with initial snapshot, live events and accepted-terminal completion."},
	{MethodRuntimeSessionUnwatch, SessionRuntimeRequest{}, EmptyResponse{}, ScopeConnection, "Private reverse request, detaches one Manager observation lease from its bound connection."},
	{MethodRuntimeSessionCancel, SessionRuntimeCancel{}, EmptyResponse{}, ScopeConnection, "Private reverse request, cancels the identified negative requestId on this authenticated binding. Available at operation capacity, completed calls are no-ops."},
	{MethodHubSessionToolsInput, SessionToolsInput{}, json.RawMessage{}, ScopeHub, "Private identified bridge input for a bound Manager; its fixed method and target are admitted by the hosting hub, not arbitrary remote RPC."},
	{MethodHubSessionToolsPeer, SessionOperationRequest{}, SessionOperationResponse{}, ScopeHub, "Private identified bridge request for the host's own sessions, limited to the peers, message and project roster operations."},
	{MethodThreadList, ThreadListParams{}, ThreadListResponse{}, ScopeBoth, "Lists threads; the daemon returns its single session."},
	{MethodThreadRead, ThreadReadParams{}, ThreadReadResponse{}, ScopeBoth, "Reads one thread and optionally subscribes to its live updates; includeTurns returns the newest bounded atomic projected items, and itemLimit caps items."},
	{MethodThreadHistoryRead, ThreadReadParams{}, ThreadHistoryReadResponse{}, ScopeBoth, "Reads history with branch-derived serving facts, the served view's execution frontier and serving instance identity. Older sources omit unavailable facts rather than guessing."},
	{MethodThreadUnsubscribe, ThreadUnsubscribeParams{}, EmptyResponse{}, ScopeBoth, "Drops this connection's live-update subscription to a thread without reading it."},
	{MethodThreadTurnsList, ThreadTurnsListParams{}, ThreadTurnsListResponse{}, ScopeBoth, "Pages atomic projected items backward (older) for lazy transcript loading; requests carry an opaque item cursor, a before position (which rebases the cursor, or with no cursor pages before it in the current transcript, for threads advertising pageBefore), or both."},
	{MethodThreadHistoryTurnsList, ThreadTurnsListParams{}, ThreadHistoryTurnsListResponse{}, ScopeBoth, "Pages history with serving facts and the whole served view's execution frontier, not the page's newest item."},
	{MethodThreadHistoryItemsFetch, ThreadHistoryItemsFetchParams{}, ThreadHistoryItemsFetchResponse{}, ScopeBoth, "Fetches full projected items at explicit transcript positions from one history incarnation, fenced by incarnation, for outline body hydration."},
	{MethodThreadTurnItemsList, ThreadTurnItemsListParams{}, ThreadTurnItemsListResponse{}, ScopeUnimplemented, "Codex-parity: paginated items for one turn. Experimental even in Codex (returns method-not-supported) and served by no evener router."},
	{MethodThreadStart, ThreadStartParams{}, ThreadStartResponse{}, ScopeHub, "Starts a new thread and attaches a live-update relay."},
	{MethodThreadResume, ThreadResumeParams{}, ThreadResumeResponse{}, ScopeHub, "Resumes an existing session and attaches its relay."},
	{MethodThreadFork, ThreadForkParams{}, ThreadForkResponse{}, ScopeHub, "Forks a thread from a source item (sourceItemKey), either replacing the turn with edited input or deferring the original input back to the client for editing (deferInput, mutually exclusive with editedInput). With `aside: true` (local evener threads only; mutually exclusive with sourceItemKey/editedInput/deferInput/label), forks the session at its tip into a side thread that inherits the parent's permissions and config. Optional `model` and `modelProvider` override the child thread's model. An optional `clientMutationId` (features.threadForkIdempotency) makes the request safe to repeat: the same id with the same parameters answers with the fork it already made, and with other parameters it is refused."},
	{MethodThreadClear, ThreadClearParams{}, ThreadClearResponse{}, ScopeBoth, "Clears the thread's conversation when no turn, queued, or approval work is unresolved."},
	{MethodThreadModelSet, ThreadModelSetParams{}, EmptyResponse{}, ScopeBoth, "Changes the session's model/provider."},
	{MethodEvenerThreadNameSet, ThreadNameSetParams{}, EmptyResponse{}, ScopeBoth, "Sets a user-chosen session title (rename)."},
	{MethodThreadReasoningEffortSet, ThreadReasoningEffortSetParams{}, EmptyResponse{}, ScopeBoth, "Sets reasoning effort, normalizing the value; validation accepts the tier vocabulary plus any level the session's model advertises."},
	{MethodThreadVisionModelSet, ThreadVisionModelSetParams{}, EmptyResponse{}, ScopeBoth, "Sets the vision side-channel routing (\"\", \"off\", or a model ref)."},
	{MethodThreadCompactStart, ThreadCompactStartParams{}, EmptyResponse{}, ScopeBoth, "Starts a context-compaction pass on the session."},
	{MethodEvenerThreadForceStop, ThreadForceStopParams{}, EmptyResponse{}, ScopeHub, "Explicitly terminates a verified local daemon and confirms exit; saved session data is retained."},
	{MethodThreadShutdown, ThreadShutdownParams{}, EmptyResponse{}, ScopeBoth, "Shuts the session down (the daemon runs it asynchronously)."},
	{MethodTurnStart, TurnStartParams{}, TurnStartResponse{}, ScopeBoth, "Starts a new user turn and reserves a turn ID."},
	{MethodTurnSteer, TurnSteerParams{}, TurnSteerResponse{}, ScopeBoth, "Sends a steering message: it joins the running turn, or opens the next one when none runs, which also wakes a stopped session."},
	{MethodTurnInterrupt, TurnInterruptParams{}, TurnInterruptResponse{}, ScopeBoth, "Cancels whatever turn the session is running; the receipt names the turn actually cancelled."},
	{MethodTurnQueue, TurnQueueParams{}, TurnQueueResponse{}, ScopeBoth, "Queues a user message for after the active turn completes."},
	{MethodTurnDrainAsSteer, TurnDrainAsSteerParams{}, TurnDrainAsSteerResponse{}, ScopeBoth, "Drains the input queue and injects it as a single steering message."},
	{MethodTurnPromoteQueuedAsSteer, TurnPromoteQueuedAsSteerParams{}, TurnPromoteQueuedAsSteerResponse{}, ScopeBoth, "Removes one queued message by index and injects it as user-sourced steering into the in-flight turn (or the next turn when none is running)."},
	{MethodTurnCancelQueued, TurnCancelQueuedParams{}, TurnCancelQueuedResponse{}, ScopeBoth, "Removes one queued message, found by its entry id wherever it stands in the queue, so it is never consumed (cancel; also the removal half of edit-and-recompose)."},
	{MethodGoalSet, GoalSetParams{}, GoalSetResponse{}, ScopeBoth, "Sets or clears the session's /goal objective."},
	{MethodNotesHumanSet, NotesHumanSetParams{}, NotesHumanSetResponse{}, ScopeBoth, "Atomically accepts the human whiteboard and a notification; returns the canonical note and mutation receipt."},
	{MethodUrlsRemove, UrlsRemoveParams{}, UrlsRemoveResponse{}, ScopeBoth, "Removes one session URL list entry by id."},
	{MethodEvenerTasksList, TaskListParams{}, TaskListResponse{}, ScopeBoth, "Lists the session's tasks."},
	{MethodEvenerMutationStatus, MutationStatusParams{}, MutationStatusResponse{}, ScopeBoth, "Reports the receipts of the named client mutations the target already knows, so a reconnecting client settles them without resending their payloads."},
	{MethodEvenerJobsList, JobsListParams{}, JobsListResponse{}, ScopeBoth, "Returns the current-session activity tree. Hub-served for exited sessions via the persisted jobs.jsonl fallback; older daemons may still return a flat array in JobsListResponse.Data."},
	{MethodEvenerJobsOutput, JobsOutputParams{}, JobsOutputResponse{}, ScopeBoth, "Reads a page of job output up to the exclusive byte offset beforeBytes. Omit beforeBytes for the latest page. The hub can read saved output for an exited local session."},
	{MethodEvenerJobsGet, JobsGetParams{}, JobsGetResponse{}, ScopeBoth, "Reads one job's metadata (the activity-tree job shape, including the untruncated command). Hub-served for exited sessions via the persisted jobs.jsonl fallback."},
	{MethodEvenerDaemonList, DaemonListParams{}, DaemonListResponse{}, ScopeHub, "Lists resident daemons with lifecycle and exact ownership identity, including archived, incompatible, and unresolved discovered processes."},
	{MethodEvenerDaemonRetire, DaemonRetireParams{}, DaemonRetireResponse{}, ScopeBoth, "Requests safe daemon retirement against exact ownership identity; reports whether the claim was accepted with the current lifecycle."},
	{MethodEvenerDaemonStatus, DaemonStatusParams{}, DaemonStatusResponse{}, ScopeDaemon, "Reports the daemon retirement lifecycle snapshot, including why the last automatic retirement attempt did not retire the process; a detached control read that never resets eligibility."},
	{MethodEvenerDaemonIdleTimeoutSet, DaemonIdleTimeoutSetParams{}, DaemonIdleTimeoutSetResponse{}, ScopeDaemon, "Retargets the automatic idle-retirement deadline (0 disables it) against exact ownership identity and answers with the current lifecycle; the Hub sets this from session archive decisions."},
	{MethodEvenerSessionMessage, SessionMessageDeliverParams{}, SessionMessageResponse{}, ScopeDaemon, "Delivers a message from another session on the hub. The hub proves the sender over its live runtime binding, and the daemon journals the message once before answering."},
	{MethodEvenerThreadTranscriptsList, ThreadTranscriptListParams{}, ThreadTranscriptListResponse{}, ScopeHub, "Lists transcript targets (subagents/related threads) for a ref."},
	{MethodEvenerThreadMetadataRead, ThreadMetadataReadParams{}, ThreadReadResponse{}, ScopeHub, "Reads one thread's metadata snapshot without turns, diagnostics, or establishing a live subscription."},
	{MethodEvenerThreadActivityRead, SessionActivityReadParams{}, SessionActivitySummary{}, ScopeBoth, "Reads cheap activity counts and context for an explicit session ref and ownership scope; unknown counts are explicit."},
	{MethodEvenerThreadDelegatesList, SessionActivityListParams{}, SessionDelegatesResponse{}, ScopeBoth, "Pages compact stable delegates logically owned by a session or its subtree; bounded by 200 rows and 256 KiB."},
	{MethodEvenerThreadJobsList, SessionActivityListParams{}, SessionJobsResponse{}, ScopeBoth, "Pages shell jobs logically owned by a session or its subtree; job output is read separately."},
	{MethodEvenerThreadWatchesList, SessionActivityListParams{}, SessionWatchesResponse{}, ScopeBoth, "Pages receiver-owned watches and bounded retained history for a session or its subtree."},
	{MethodEvenerSubagentPreview, EvenerSubagentPreviewParams{}, EvenerSubagentPreviewResponse{}, ScopeHub, "Reads a bounded lazy preview of a subagent transcript's latest direct items."},
	{MethodEvenerPathsComplete, PathsCompleteParams{}, PathsCompleteResponse{}, ScopeHub, "Path autocompletion for a prefix."},
	{MethodEvenerFilesSearch, FilesSearchParams{}, FilesSearchResponse{}, ScopeHub, "Fuzzy-searches files and directories under a session's live working directory or an explicit host directory, honoring .gitignore and secret-path masks."},
	{MethodEvenerDirsCreate, DirsCreateParams{}, DirsCreateResponse{}, ScopeHub, "Creates a missing working directory and its parents for Spawn preflight."},
	{MethodEvenerProjectsRecent, ProjectsRecentParams{}, ProjectsRecentResponse{}, ScopeHub, "Lists the most recently used project working directories (session creation path-dropdown options; default cap 15)."},
	{MethodEvenerPathValidate, PathValidateParams{}, PathValidateResponse{}, ScopeHub, "Validates a launch path."},
	{MethodEvenerGitHead, GitHeadParams{}, GitHeadResponse{}, ScopeHub, "Reads a working directory's git HEAD, and its sanitized origin remote URL when requested."},
	{MethodEvenerMobilePairing, MobilePairingParams{}, MobilePairingResponse{}, ScopeHub, "Creates a pairing link that gives one phone its own revocable sign-in. An unused link stops working after 30 days."},
	{MethodEvenerDevicePairingCreate, DevicePairingCreateParams{}, DevicePairingInvitation{}, ScopeHub, "Creates a short-lived device pairing invitation."},
	{MethodEvenerDevicePairingRead, DevicePairingParams{}, DevicePairingStatus{}, ScopeHub, "Lists pending device claims for explicit comparison."},
	{MethodEvenerDevicePairingApprove, DevicePairingApproveParams{}, DevicePairingStatus{}, ScopeHub, "Approves one device key for encrypted credential delivery."},
	{MethodEvenerDevicePairingCancel, DevicePairingParams{}, DevicePairingStatus{}, ScopeHub, "Revokes a device pairing invitation."},
	{MethodEvenerSignInList, EmptyParams{}, SignInListResponse{}, ScopeHub, "Lists the clients that hold their own hub sign-in, the requesting one first."},
	{MethodEvenerSignInRevoke, SignInRevokeParams{}, EmptyResponse{}, ScopeHub, "Signs out one client and closes its open connections, the requesting one included."},
	{MethodEvenerSignInCreateLink, EmptyParams{}, SignInCreateLinkResponse{}, ScopeHub, "Creates a short-lived link that signs in one browser."},
	{MethodEvenerNavigationRead, NavigationReadParams{}, NavigationReadResponse{}, ScopeHub, "Reads one bounded, revisioned hub navigation resource as a normalized v3 snapshot or delta, optionally conditional on its exact base."},
	{MethodEvenerFavoriteSet, FavoriteSetParams{}, FavoriteSetResponse{}, ScopeHub, "Sets or clears a project favorite and returns the committed navigation invalidation targets."},
	{MethodEvenerArchiveSet, ArchiveParams{}, ArchiveResponse{}, ScopeHub, "Sets or clears an explicit project or session archive decision and returns its committed navigation receipt, or marks that receipt deferred when the decision persisted but its refresh deadline expired."},
	{MethodEvenerProjectDelete, ProjectDeleteParams{}, ProjectDeleteResponse{}, ScopeHub, "Deletes every removable session in one path-validated local project and returns detailed outcomes plus its committed navigation receipt."},
	{MethodEvenerSessionDelete, SessionDeleteParams{}, SessionDeleteResponse{}, ScopeHub, "Deletes one ended or confirmed-crashed local session; by default only the named session is removed, and includeChildren also removes an ended ACP root's delegated child transcripts after its tree-delete confirmation. Live or concurrently reserved targets are returned in skipped, and successful cleanup includes its committed navigation receipt."},
	{MethodEvenerPinSectionRename, PinSectionRenameParams{}, PinSectionRenameResponse{}, ScopeHub, "Renames a named pin section and returns its canonical summary and committed navigation receipt."},
	{MethodEvenerPinSectionDelete, PinSectionDeleteParams{}, PinSectionDeleteResponse{}, ScopeHub, "Deletes a named pin section and returns its removed membership and committed navigation receipt."},
	{MethodEvenerSessionPinAssign, SessionPinAssignParams{}, SessionPinAssignResponse{}, ScopeHub, "Assigns a top-level session to a named pin section and returns the canonical assignment and committed navigation receipt."},
	{MethodEvenerSessionPinUnpin, SessionPinUnpinParams{}, SessionPinUnpinResponse{}, ScopeHub, "Removes a top-level session's named pin assignment and returns its committed navigation receipt."},
	{MethodEvenerSessionSeenSet, SessionSeenSetParams{}, SessionSeenSetResponse{}, ScopeHub, "Marks sessions seen through a hub or daemon timestamp the client showed (a row's turn end, or a session's last-moved time), or unread, on the hub (S4), and returns the committed navigation receipt. Live rows then carry unseen and seen_through from the hub's marker."},
	{MethodEvenerSearch, SearchParams{}, SearchResponse{}, ScopeHub, "Searches live and past sessions by ID, title, prompt, or working directory. The separate inSessions group includes hits and snippets from indexed messages. Each message must contain every unquoted word as a word prefix and each quoted phrase as consecutive whole words in order. Scope filters all groups. Use sessionKind all to include subagents throughout. Group children by topLevel when present."},
	{MethodEvenerArchivedList, ArchivedListParams{}, ArchivedListResponse{}, ScopeHub, "Lists one project's archived sessions, newest first, a page at a time: the key names the project and the catalog is a hint (a project that moved between projects and archived projects is read from the one holding it now, and the response says which catalog it read), and the cursor continues from the previous page. The rows are navigation session summaries. Each response carries the whole list's revision; a first-page read naming the revision it holds is answered unchanged, with no rows, while the list has not changed. The list has no invalidation of its own."},
	{MethodEvenerActivityRead, ActivityReadParams{}, ActivityReadResponse{}, ScopeHub, "Reads the pulse meter (seven one-minute activity counts over the whole tree), running subagents, quiet time, the newest tool intent and when the tree last moved, of the hub's live top-level sessions and its attached hosts' (S5). A client polls it while a Board or session is on screen; it is never part of navigation."},
	{MethodEvenerNoticesList, EmptyParams{}, NoticesListResponse{}, ScopeHub, "Lists the hub's notices (S11): provider instances on this hub that need signing in again, hosts that are offline, and installed plugins that are broken, each with the live sessions it blocks when the hub can count them. evener/notices/changed announces every change."},
	{MethodEvenerHarnessesList, HarnessListParams{}, HarnessListResponse{}, ScopeHub, "Lists available harness descriptors."},
	{MethodEvenerHarnessList, EmptyParams{}, HarnessInventoryResponse{}, ScopeHub, "Lists external harnesses and operations on this host."},
	{MethodEvenerHarnessAction, HarnessActionParams{}, HarnessActionResponse{}, ScopeHub, "Starts an external harness operation on this host."},
	{MethodEvenerHarnessSetMode, HarnessSetModeParams{}, HarnessSetModeResponse{}, ScopeHub, "Sets an external harness's MCP mode (traditional or full) in the host registry overlay."},
	{MethodEvenerHarnessDiagnostic, HarnessDiagnosticParams{}, HarnessDiagnosticResponse{}, ScopeHub, "Reads one external harness's latest recorded launch failure on this host: the full diagnostic and its plain-text rendering, or an empty response when none is recorded."},
	{MethodEvenerHarnessOptions, HarnessOptionsParams{}, HarnessOptionsResponse{}, ScopeHub, "Lists the config option selectors one external harness advertises for new sessions."},
	{MethodEvenerUpgrade, UpgradeParams{}, UpgradeResponse{}, ScopeHub, "Performs or reports an Evener binary upgrade."},
	{MethodEvenerUpdateCheck, UpdateCheckParams{}, UpdateCheckResponse{}, ScopeHub, "Compares the running hub build against a release channel's current commit and reports whether that channel's build can be installed."},
	{MethodEvenerUpdateApply, UpdateApplyParams{}, UpdateApplyResponse{}, ScopeHub, "Downloads and installs a channel's build, then execs it in place of the running hub."},
	{MethodEvenerHubRestart, HubRestartParams{}, HubRestartResponse{}, ScopeHub, "Execs the binary at the hub's recorded launch path in place, after verifying it is a working Evener binary; refused when the platform has no in-place exec or the launch path is unusable."},
	{MethodEvenerHubScheduleList, EmptyParams{}, ScheduleListResponse{}, ScopeHub, "Lists scheduled jobs on this hub with definitions, derived next occurrences, runtime summaries, schedules directory, and load warnings."},
	{MethodEvenerHubScheduleRuns, ScheduleRunsParams{}, ScheduleRunsResponse{}, ScopeHub, "Pages one scheduled job's terminal run records, newest first."},
	{MethodEvenerHubScheduleSetEnabled, ScheduleSetEnabledParams{}, EmptyResponse{}, ScopeHub, "Rewrites enabled in one scheduled job's TOML definition, clearing a streak pause and rebasing last_slot when enabling, and confirms Disable only once the job can no longer dispatch."},
	{MethodEvenerHubScheduleRunNow, ScheduleRunNowParams{}, ScheduleRunNowResponse{}, ScopeHub, "Starts one manual run for a scheduled job without modifying last_slot; refuses with active_run while a run is live or target_busy when the target is busy."},
	{MethodEvenerHubScheduleDelete, ScheduleDeleteParams{}, EmptyResponse{}, ScopeHub, "Removes a scheduled job's TOML definition file and cancels any live run."},
	{MethodEvenerAuthStatus, AuthStatusParams{}, AuthStatusResponse{}, ScopeHub, "Reports auth/credential status for a provider."},
	{MethodEvenerAuthTest, AuthTestParams{}, AuthTestResponse{}, ScopeHub, "Tests the effective credentials for one configured provider instance without starting a session."},
	{MethodEvenerAuthLoginStart, AuthLoginStartParams{}, AuthLoginStartResponse{}, ScopeHub, "Begins an OAuth login flow; returns a flow ID and URL."},
	{MethodEvenerAuthLoginComplete, AuthLoginCompleteParams{}, AuthLoginCompleteResponse{}, ScopeHub, "Completes OAuth login; broadcasts evener/auth/updated."},
	{MethodEvenerAuthLogout, AuthLogoutParams{}, AuthLogoutResponse{}, ScopeHub, "Logs out a provider; broadcasts evener/auth/updated."},
	{MethodEvenerAuthList, EmptyParams{}, AuthListResponse{}, ScopeHub, "Lists auth status for all providers."},
	{MethodEvenerAuthApiKeySet, AuthApiKeySetParams{}, AuthStatusResponse{}, ScopeHub, "Stores a provider API key; broadcasts evener/auth/updated."},
	{MethodEvenerAuthApiKeyClear, AuthApiKeyClearParams{}, AuthStatusResponse{}, ScopeHub, "Clears a provider's stored file-layer key only, leaving any OAuth/ADC/env credential untouched; broadcasts evener/auth/updated."},
	{MethodEvenerAuthApiKeyConditionalSet, ApiKeyConditionalSetParams{}, ApiKeyConditionalSetResponse{}, ScopeHub, "Conditionally stores a provider API key: re-resolves the instance's credential source and configuration revision under the credential write lock and refuses a stale revision or a non-writable scheme; broadcasts evener/auth/updated when it writes."},
	{MethodEvenerAuthCredentialJsonSet, AuthCredentialJsonSetParams{}, AuthStatusResponse{}, ScopeHub, "Stores a Google credential JSON (service-account or application-default) for a gcp-adc instance after validating it; broadcasts evener/auth/updated."},
	{MethodEvenerAuthDeviceStart, AuthDeviceStartParams{}, AuthDeviceStartResponse{}, ScopeHub, "Begins a device-code auth flow (or signals fallback)."},
	{MethodEvenerAuthDevicePoll, AuthDevicePollParams{}, AuthDevicePollResponse{}, ScopeHub, "Polls a device-code flow; broadcasts evener/auth/updated when authorized."},
	{MethodEvenerLaunchResolve, LaunchConfigResolveParams{}, LaunchConfigResolved{}, ScopeHub, "Resolves the effective launch config for a cwd."},
	{MethodEvenerLaunchSchema, EmptyParams{}, LaunchOptionSchemaResponse{}, ScopeHub, "Returns the launch-option schema."},
	{MethodEvenerLaunchGetLayer, LaunchConfigGetLayerParams{}, LaunchConfigLayer{}, ScopeHub, "Reads one launch-config layer (global/project)."},
	{MethodEvenerLaunchSetLayer, LaunchConfigSetLayerParams{}, LaunchConfigResolved{}, ScopeHub, "Writes a launch-config layer; broadcasts evener/launch/updated."},
	{MethodEvenerLaunchTrustRepo, LaunchConfigTrustRepoParams{}, LaunchConfigResolved{}, ScopeHub, "Trusts a repo's launch config by hash; broadcasts evener/launch/updated."},
	{MethodModelList, ModelListParams{}, ModelListResponse{}, ScopeBoth, "Lists available models with launch diagnostics."},
	{MethodEvenerInstanceList, EmptyParams{}, InstanceListResponse{}, ScopeHub, "Lists configured provider instances."},
	{MethodEvenerInstanceCreate, InstanceCreateParams{}, InstanceListResponse{}, ScopeHub, "Creates a provider instance; returns the updated list."},
	{MethodEvenerInstanceEdit, InstanceEditParams{}, InstanceListResponse{}, ScopeHub, "Edits a provider instance; returns the updated list."},
	{MethodEvenerInstanceRemove, InstanceRemoveParams{}, InstanceListResponse{}, ScopeHub, "Removes a provider instance; returns the updated list."},
	{MethodEvenerInstanceSetDefault, InstanceSetDefaultParams{}, InstanceListResponse{}, ScopeHub, "Sets the default provider instance; returns the updated list."},
	{MethodEvenerInstanceSetDisabled, InstanceSetDisabledParams{}, InstanceListResponse{}, ScopeHub, "Sets one instance's hub availability; returns the updated list."},
	{MethodEvenerInstanceSetModelDisabled, InstanceSetModelDisabledParams{}, InstanceListResponse{}, ScopeHub, "Enables or disables one model row on an instance; returns the updated list."},
	{MethodEvenerInstanceRefreshModels, InstanceRefreshModelsParams{}, InstanceListResponse{}, ScopeHub, "Fetches the instance's live model listing, then returns the updated list."},
	{MethodEvenerInstanceModelGet, InstanceModelGetParams{}, InstanceModelDetailResponse{}, ScopeHub, "Reads one model row's effective capabilities, provenance, and authored overrides on an instance."},
	{MethodEvenerInstanceModelEdit, InstanceModelEditParams{}, InstanceModelEditResponse{}, ScopeHub, "Creates, edits, resets, or removes per-model capability and routing overrides on an instance; returns the updated list and model detail."},
	{MethodEvenerPluginCheckNow, EmptyParams{}, PluginCheckNowResponse{}, ScopeHub, "Runs one hub auto-upgrade pass. It refreshes registered marketplaces first and can install updates for opted-in plugins. Check both updated and errors in the result."},
	{MethodEvenerPluginPreview, PluginPreviewParams{}, PluginPreviewResponse{}, ScopeHub, "Lists plugin candidates, selection, contents, and diagnostics for the given launch settings. Starts no session and runs no plugin commands."},
	{MethodEvenerMarketplaceList, EmptyParams{}, MarketplaceListResponse{}, ScopeHub, "Lists registered plugin marketplaces."},
	{MethodEvenerMarketplaceAdd, MarketplaceAddParams{}, MarketplaceListResponse{}, ScopeHub, "Registers a plugin marketplace; returns the updated list."},
	{MethodEvenerMarketplaceRemove, MarketplaceNameParams{}, MarketplaceListResponse{}, ScopeHub, "Unregisters a marketplace and returns the updated list. Installed plugins stay registered. Check for an applied removal before retrying a cleanup or list error."},
	{MethodEvenerMarketplaceRefresh, MarketplaceNameParams{}, MarketplaceListResponse{}, ScopeHub, "Refreshes the catalog and stamps lastUpdated. An intact pin stays fixed. A first fetch, a moved or repaired clone, and a directory refresh all signal a marketplace change."},
	{MethodEvenerMarketplaceEdit, MarketplaceEditParams{}, MarketplaceListResponse{}, ScopeHub, "Renames a marketplace or replaces its source, or both. A source change fetches the new catalog. A rename also changes installed registry keys. Returns the updated marketplace list."},
	{MethodEvenerMarketplaceBrowse, MarketplaceBrowseParams{}, MarketplaceBrowseResponse{}, ScopeHub, "Reads the catalog, fetching an unfetched source if necessary. Lists parsed plugins and omits skipped entries."},
	{MethodEvenerPluginList, EmptyParams{}, PluginListResponse{}, ScopeHub, "Lists installed plugins."},
	{MethodEvenerPluginComponents, PluginComponentsParams{}, PluginComponentsResponse{}, ScopeHub, "Loads component names, hook event counts, and warnings in target order. Provide a plugin and marketplace, or a path. An invalid target form rejects the batch. A load failure affects only its own result."},
	{MethodEvenerPluginInstall, PluginRefParams{}, PluginListResponse{}, ScopeHub, "Installs the catalog entry with enabled set to true and autoUpgrade set to false. Returns the installed list."},
	{MethodEvenerPluginUpgrade, PluginRefParams{}, PluginListResponse{}, ScopeHub, "Resolves the plugin from its marketplace again. An unchanged revision or an in-place source leaves the installation alone. Returns the installed list."},
	{MethodEvenerPluginRemove, PluginRefParams{}, PluginListResponse{}, ScopeHub, "Uninstalls a plugin and returns the installed list. Cleanup of its cached copy can fail after the registry change."},
	{MethodEvenerPluginEnable, PluginRefParams{}, PluginListResponse{}, ScopeHub, "Enables a plugin by default for future launches and returns the installed list."},
	{MethodEvenerPluginDisable, PluginRefParams{}, PluginListResponse{}, ScopeHub, "Disables a plugin by default for future launches. Explicit selection can still include it. Returns the installed list."},
	{MethodEvenerPluginSetAutoUpgrade, PluginSetAutoUpgradeParams{}, PluginListResponse{}, ScopeHub, "Sets an installed plugin's auto-upgrade flag; returns the updated list."},
	{MethodEvenerPluginCheckUpdates, EmptyParams{}, PluginListResponse{}, ScopeHub, "Checks for different revisions without installing plugins. Refreshes fetched, unpinned Git marketplaces within a budget. Compares plugin sources by remote revision, pin, or tree in the local clone. Failed lookups give no update flag. Returns the installed list with updateAvailable for detected changes. Allow more than the hub check deadline of 100 seconds."},
	{MethodEvenerCommandList, EmptyParams{}, CommandListResponse{}, ScopeHub, "Lists loaded slash commands (name, plugin, description, source: plugin, project, or user) for catalog/autocomplete display."},
	{MethodEvenerSpawnSlashCatalog, SpawnSlashCatalogParams{}, SpawnSlashCatalogResponse{}, ScopeHub, "Pre-session slash catalog for the spawn form: the commands and skills a session started with this cwd, harness, and launch overrides would offer."},
	{MethodEvenerMCPOverview, MCPOverviewParams{}, SettingsMCPOverview{}, ScopeHub, "Returns the host-scoped MCP server overview for a working directory (default: the host's configured discovery directory), including probe status and optional OAuth eligibility, state, scopes, issuer, and endpoint fingerprint."},
	{MethodMCPServerOAuthLogin, MCPServerOAuthLoginParams{}, MCPServerOAuthLoginResponse{}, ScopeHub, "Starts or retries an MCP OAuth sign-in for one resolved server, returning an authorize URL and flow ID, or clientRequired with an expiring continuation when the authorization server needs user-entered client details."},
	{MethodMCPServerOAuthComplete, MCPServerOAuthCompleteParams{}, MCPServerOAuthCompleteResponse{}, ScopeHub, "Completes an MCP OAuth sign-in from the pasted redirect URL, exchanging the code on the serving host and emitting mcpServer/oauthLogin/completed; returns name, plus restart, clientRequired, and continuation when the caller must start over."},
	{MethodMCPServerOAuthLogout, MCPServerOAuthLogoutParams{}, MCPServerOAuthLogoutResponse{}, ScopeHub, "Signs out an MCP OAuth server on the serving host by deleting its token and challenge records, returning whether credentials were removed and a sanitized warning when best-effort revocation failed."},
	{MethodEvenerSettingsOverview, EmptyParams{}, SettingsOverviewResponse{}, ScopeHub, "Returns the settings overview field bag: hub/runtime, storage, agent roster, and probed MCP servers — the five template-only settings sections' data."},
	{MethodEvenerSettingsTranscriptDisplayGet, EmptyParams{}, TranscriptDisplayDefaults{}, ScopeHub, "Reads the canonical Desktop and Mobile transcript-display defaults."},
	{MethodEvenerSettingsTranscriptDisplayPatch, TranscriptDisplayDefaultsPatchParams{}, TranscriptDisplayPatchResponse{}, ScopeHub, "Updates one transcript-display default using an expected revision and returns the canonical value."},
	{MethodEvenerSettingsSpeechSet, SpeechSettingsSetParams{}, SpeechSettings{}, ScopeHub, "Selects the provider and model for draft transcription or turns it off with two empty fields."},
	{MethodEvenerSettingsKeybindingsGet, EmptyParams{}, KeybindingsOverrides{}, ScopeHub, "Reads the canonical user keybinding overrides (version, revision, rules)."},
	{MethodEvenerSettingsKeybindingsPatch, KeybindingsPatchParams{}, KeybindingsOverrides{}, ScopeHub, "Replaces the user keybinding overrides using an expected revision and returns the canonical value."},
	{MethodEvenerSettingsAgentsDocGet, EmptyParams{}, AgentsDocResponse{}, ScopeHub, "Reads the personal AGENTS.md under the user config root: its path, whether it exists, and its content."},
	{MethodEvenerSettingsAgentsDocSet, AgentsDocSetParams{}, AgentsDocResponse{}, ScopeHub, "Replaces the personal AGENTS.md whole (no precondition); broadcasts evener/settings/agentsDoc/changed."},
	{MethodEvenerSettingsSkillDirsGet, EmptyParams{}, SkillDirsResponse{}, ScopeHub, "Reads the built-in home and user-config skill directories this host scans, for the Settings skill-directory reference."},
	{MethodEvenerSandboxEscalationResolve, SandboxEscalationResolveParams{}, EmptyResponse{}, ScopeBoth, "Delivers a human's approve/deny decision for a pending sandbox-exemption escalation (M7); the daemon unblocks the waiting tool-exec goroutine, the hub relays."},
	{MethodEvenerACPPermissionResolve, ACPPermissionResolveParams{}, EmptyResponse{}, ScopeBoth, "Deliver the selected ACP option to the live worker that owns this request."},
	{MethodEvenerDelegateStop, DelegateStopParams{}, DelegateStopResponse{}, ScopeBoth, "Ends one subagent's current run at the user's request (S6): that subagent alone, while the subagents it started keep running; the root's daemon serves it, the hub relays. Answers stopping or notRunning."},
	{MethodEvenerJobsStop, SessionStopRequest{}, SessionStopResponse{}, ScopeBoth, "Runs the human job_stop owner for a typed job_ target (includeChildren stops only immediate shell children) or owned_delegate dlg_ target (recursive owned subtree). The separate delegate mode ends only one run."},
	{MethodEvenerHostRequest, HostRequestParams{}, HostForwardedResult{}, ScopeHub, "Forwards one hub-scoped admin RPC to a named remote host's hub through the allow-listed proxy (component 07a); the result is the forwarded method's own result, verbatim — an opaque JSON object, not a wrapper, so a typed client must treat the result as unknown and cast it to the forwarded method's own result type (see HostForwardedResult)."},
	{MethodEvenerHostAttach, HostAttachParams{}, HostAttachResponse{}, ScopeHub, "Explicitly attaches one configured remote host by name through the Ensure-backed dialing seam (component 06's Connect action); a mutation and the only browser-reachable attach trigger, idempotent while attached, returning the host's post-attach state."},
	{MethodEvenerHostAdd, HostAddParams{}, HostMutationResult{}, ScopeHub, "Registers one host entry (its full entry: name, ssh address, user, key path, and the host's paths and roots) into the machine-managed hub.toml; validates like hub.toml loading and refuses a name the live set already holds. Result is the mutation-result union: committed, committed-with-teardown-failure, collision-dropped, or the keyless-add ambiguous arm."},
	{MethodEvenerHostList, EmptyParams{}, HostListResponse{}, ScopeHub, "Lists every known host with truthful online state; never dials — attached rows read the live channel, offline rows render last-known state."},
	{MethodEvenerHostStatus, HostStatusParams{}, HostStatusResponse{}, ScopeHub, "Returns one host's list row for a single named host; never dials."},
	{MethodEvenerHostRemove, HostRemoveParams{}, HostMutationResult{}, ScopeHub, "Deregisters one live host entry, stopping its supervisor and dropping its channel; every live host is removable here. Result is the mutation-result union, whose committed and teardown-failure arms carry the dedicated removed row."},
	{MethodEvenerHostUpdate, HostUpdateParams{}, HostMutationResult{}, ScopeHub, "Edits one live host entry in place (every field but the name; the name is the target) and retires the host's channel with the identity it replaced; the edit is written into the machine-managed hub.toml. Result is the mutation-result union."},
	{MethodEvenerHostTeardownRetry, HostTeardownRetryParams{}, HostTeardownRetryResult{}, ScopeHub, "Resumes one named teardown remnant by its opaque id: gate first, claim under the mutation lock, the pinned teardown run to completion with a bounded deadline, then finalization from the observed result. Result is the six-arm outcome x hostKind union; an unknown or purged id is the typed teardown-unknown-key refusal."},
	{MethodEvenerHostTeardownRecover, HostTeardownRecoverParams{}, HostTeardownRecoverResult{}, ScopeHub, "Clears an open remnant whose pinned target is unresolvable, on an authenticated operator's audited teardown-verified-absent attestation: gate first, the safety checks immediately before the clearing write, the attestation recorded on the original receipt beside remnantResolvedAt, and a typed resolved-remnant record persisted in the same atomic write."},
	{MethodEvenerHostPlan, HostPlanParams{}, HostPlanResult{}, ScopeHub, "Plans one deploy against a named host and mints the single-use confirmation token evener/host/deploy consumes: refreshes the host's preflight facts without a gate, probes its running state, and answers with either the plan plus token (HostPlanPlanned) or the no-token arm (HostPlanNoToken) naming why nothing was minted and whether the refusal is terminal."},
	{MethodEvenerHostDeploy, HostDeployParams{}, HostDeployResponse{}, ScopeHub, "Consumes a plan's confirmation token and starts the deploy operation it names: dedup-first on the client operation ID, then the token's single-use consume under the host gate after the running probe and under-gate re-resolution, and a durable pending operation record whose worker runs the 04b deploy path outside the RPC."},
	{MethodEvenerHostRestart, HostRestartParams{}, HostRestartResponse{}, ScopeHub, "Starts a restart operation for one named host: dedup on the client operation ID and the intended (generation, incarnation id) pair, the gated under-gate re-resolution and terminal-operation scan, then a durable pending operation record whose worker runs the 04b restart path outside the RPC."},
	{MethodEvenerHostOperations, HostOperationsParams{}, HostOperationsResponse{}, ScopeHub, "Reads the operation store's deploy/restart records as one bounded listing, ascending by the controller-assigned id: host-pinned reads echo the effective (generation, incarnationId) pair, unfiltered cross-host reads list each host's current pair, and limit defaults to 50 and caps at 200. Never dials; a remote origin is refused."},
	{MethodEvenerHostRunning, HostRunningParams{}, HostRunningResponse{}, ScopeHub, "Serves one hub's own running build revision and authoritative health to the controller probing it over an attached session, presenting the caller's required fencing epoch: process start time is present exactly when the hub knows it, and healthy reflects the local restart-required predicate, the owner-set minimum-free-space knob, and the state-root write probe."},
	{MethodEvenerHostPushCredentials, HostPushCredentialsParams{}, HostPushCredentialsResponse{}, ScopeHub, "Copies the controller's local provider-instance keys to one named remote host (component 07c): each local store key is joined to the host's own instance by name (the lookup folds case), and the HOST's own spelling of the matched entry is what travels as Provider to evener/auth/status and evener/auth/apiKey/conditionalSet, the host classifies and writes its own store, and each entry reports added/updated/skipped/failed."},
	{MethodEvenerHostProvisionPlan, HostProvisionPlanParams{}, HostProvisionPlanResponse{}, ScopeHub, "Computes the selectable dry run for provisioning one named host: the controller inventories its own providers, credentials, marketplaces, plugins, AGENTS.md, portable launch defaults, mcp.json servers, skills, and commands, joins them against the attached host's secret-free evener/host/provision/inspect answer, and returns every item's action (add/unchanged/conflict/skip/action-needed/requires-upgrade), its default selection, dependency links, and overwrite policy. It never returns a secret value and is controller-local: it admits no remote origin."},
	{MethodEvenerHostProvisionInspect, EmptyParams{}, HostProvisionInspectResponse{}, ScopeHub, "Serves one host's secret-free provisioning inventory to its controller over the attach bridge: provider and user-file digests, credential-source summaries, plugin and marketplace rows, the personal AGENTS.md digest, and the portable global launch defaults. It admits only the attached controller session."},
	{MethodEvenerHostProvisionApplyConfig, HostProvisionApplyConfigParams{}, HostProvisionApplyConfigResponse{}, ScopeHub, "Merges selected providers.toml entries, global mcp.json servers, user skills, and user commands into the host's own configuration under its local locks, returning secret-free per-item results. It admits only the attached controller session."},
	{MethodEvenerHostProvisionRun, HostProvisionRunParams{}, HostProvisionRunResponse{}, ScopeHub, "Starts one durable provisioning run for a named host: validates the client operation ID, the intended (generation, incarnationId) pair, and the selected plan item IDs; dedups on the client operation ID first; fences an open teardown remnant and the per-host gate; writes one pending `provision` operation record under the gate; and answers with it while a worker under the controller-lifetime context executes the selections. Controller-local: it admits no remote origin."},
	{MethodEvenerSessionImage, SessionImageParams{}, SessionImageResponse{}, ScopeHub, "Fetches one image out of the recipient hub's own local session state for the controller's host-qualified image routes (component 05): SHA addresses a replayed transcript image and Path a relative file in the session's current working directory, or an absolute file in that directory or its retained artifacts directory; the sha branch enforces the 8 MiB bound while scanning, and the media type is re-derived from the bytes. Never an HTTP route."},
	{MethodEvenerSessionDocument, SessionDocumentParams{}, SessionDocumentResponse{}, ScopeHub, "Reads one document out of the recipient hub's own local session state for the controller's host-qualified /doc/file proxy (S7): the path is resolved inside the session's working directory by the local route's rule and refused as pathOutsideSession when it leads out; the answer is the file's first 512 KiB, its true size, the sha256 of the whole file (up to 16 MiB) and its modification time. Never an HTTP route."},
	{MethodEvenerHTMLDisplayRead, HTMLDisplayReadParams{}, HTMLDisplayReadResponse{}, ScopeHub, "Reads immutable HTML source only when the recipient owns a matching successful display in the named local session."},
	{MethodEvenerSessionDocumentChunk, SessionDocumentChunkParams{}, SessionDocumentChunkResponse{}, ScopeHub, "Serves one bounded window of a document out of the recipient hub's own local session state for the controller's host-qualified format=download route: the path is resolved by the local route's rule and refused as pathOutsideSession when it leads out; each answer names its offset, the file's size, a version token that changes when the file does, and at most 512 KiB of bytes, and an owner that cannot read the whole window refuses instead of answering short. Never an HTTP route."},
}

// MissingMutationFieldError reports a retry-safe mutation whose params lack a
// required field, or carry it empty.
type MissingMutationFieldError struct {
	Field string
}

func (e MissingMutationFieldError) Error() string {
	return e.Field + " is required"
}

// mutationRequiredFields lists, per mutation method, the identity and
// precondition fields ValidateMutationParams requires.
var mutationRequiredFields = map[string][]string{
	MethodTurnStart:                {"clientMutationId", "expectedInstanceId"},
	MethodTurnSteer:                {"clientMutationId", "expectedInstanceId"},
	MethodTurnInterrupt:            {"clientMutationId", "expectedInstanceId"},
	MethodTurnQueue:                {"clientMutationId", "expectedInstanceId"},
	MethodTurnDrainAsSteer:         {"clientMutationId", "expectedInstanceId", "expectedQueueRevision"},
	MethodTurnPromoteQueuedAsSteer: {"clientMutationId", "expectedInstanceId", "expectedEntryId"},
	MethodTurnCancelQueued:         {"clientMutationId", "expectedInstanceId", "expectedEntryId"},
	MethodThreadClear:              {"clientMutationId", "expectedInstanceId"},
	MethodNotesHumanSet:            {"clientMutationId", "expectedInstanceId"},
	MethodUrlsRemove:               {"clientMutationId", "expectedInstanceId"},
}

// ValidateMutationParams enforces the flag-day v2 identity and precondition
// fields before a mutation reaches either Hub or daemon handlers.
func ValidateMutationParams(method string, raw json.RawMessage) error {
	// No control mutation requires a turn id: control is session-scoped, and it
	// applies to whatever the session is running. What remains required is the
	// identity every retry-safe mutation needs, plus the preconditions that name
	// a real object rather than a moment in time.
	required := mutationRequiredFields[method]
	if len(required) == 0 {
		return nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	for _, name := range required {
		value, ok := fields[name]
		if !ok {
			return MissingMutationFieldError{Field: name}
		}
		if name == "expectedQueueRevision" {
			var revision uint64
			if strings.TrimSpace(string(value)) == "null" || json.Unmarshal(value, &revision) != nil {
				return fmt.Errorf("%s must be an unsigned integer", name)
			}
			continue
		}
		var text string
		if err := json.Unmarshal(value, &text); err != nil || strings.TrimSpace(text) == "" {
			return MissingMutationFieldError{Field: name}
		}
	}
	return nil
}

// Notifications is the AppWire server→client notification catalog. A nil
// Payload marks a notification whose shape is not described by a Go type;
// none are, today — every notification declares a real payload type (kata
// 4j2t retired the last holdout, evener/attention/changed, by relocating its
// payload type from hubcore into this package). Notifications that carry no
// fields at all declare EmptyParams, so "no payload" and "payload
// undescribed" read differently. The constant NotifyEvenerContextPressure is
// intentionally absent — it is defined but emitted by nothing (context
// pressure rides on the Thread snapshot and ThreadStatusChangedParams.Meters).
var Notifications = []NotificationSpec{
	{NotificationRuntimeSessionObservation, SessionRuntimeObservation{}, "Targeted private bound-connection status observation or consumer end. Not a durable job_watch delivery."},
	{NotifyThreadStarted, ThreadStartedParams{}, "Session started; carries the initial Thread snapshot."},
	{NotifyThreadClosed, ThreadClosedParams{}, "Session ended."},
	{NotifyThreadStatusChanged, ThreadStatusChangedParams{}, "Thread status (type + active flags) changed."},
	{NotifyThreadQueueChanged, ThreadQueueChangedParams{}, "The per-session input queue depth/preview changed."},
	{NotifyConversationProvenanceChanged, ConversationProvenanceChangedParams{}, "Authoritative conversational admission, retirement or request coverage changed."},
	{NotifyPendingMutationsChanged, PendingMutationsChangedParams{}, "The accepted inputs still waiting to reach the transcript changed; carries the whole new set, as thread/read returns it but without the bytes of its images."},
	{NotifyThreadNameChanged, ThreadNameChangedParams{}, "The session title changed (generated or user-renamed)."},
	{NotifyThreadModelChanged, ThreadModelChangedParams{}, "The session's model/provider changed mid-session (thread/model/set or an equivalent switch)."},
	{NotifyThreadReasoningEffortChanged, ThreadReasoningEffortChangedParams{}, "The session's reasoning effort changed mid-session (thread/reasoning-effort/set)."},
	{NotifyThreadVisionModelChanged, ThreadVisionModelChangedParams{}, "The session's vision side-channel routing changed mid-session (thread/vision-model/set)."},
	{NotifyWarning, WarningParams{}, "Non-fatal diagnostic. Also used for cancelled turns."},
	{NotifyEvenerThreadModelRetry, ThreadModelRetryParams{}, "A model call failed with a retryable error and will be retried after a wait. Ephemeral liveness state, not a thread item."},
	{NotifyEvenerJobStarted, EvenerJobParams{}, "A background job started."},
	{NotifyEvenerJobFinished, EvenerJobParams{}, "A background job finished; the job carries status/reason/exitCode/output."},
	{NotifyEvenerDelegateUpdated, EvenerDelegateParams{}, "A stable delegate projection changed."},
	{NotifyEvenerJobsTreeUpdated, JobsTreeUpdatedParams{}, "The current-session activity tree changed; clients refresh the jobs tree."},
	{NotifyEvenerAuthUpdated, EvenerAuthUpdatedParams{}, "Broadcast after a successful auth mutation or provider-instance CRUD/live-model change, including a launch model list refresh that changed what a picker showed. Clients refresh auth state, the instance list and their model list."},
	{NotifyMCPServerOAuthLoginCompleted, NotifyMCPServerOAuthLoginCompletedParams{}, "Broadcast after an MCP OAuth login completion attempt; carries the server name, success flag, and a sanitized error description when completion failed."},
	{NotifyEvenerLaunchUpdated, EvenerLaunchUpdatedParams{}, "Broadcast after a launch layer/trust mutation. Clients refresh launch config."},
	{NotifyEvenerAttentionChanged, AttentionChangedPayload{}, "Hub-derived attention transitions for live sessions plus authoritative badge summary. Hub-originated; never sent by daemons."},
	{NotifyEvenerNavigationInvalidated, NavigationInvalidatedPayload{}, "Hub-derived scoped navigation-resource invalidation. Clients conditionally revalidate only the named loaded resources."},
	{NotifyEvenerMarketplaceUpdated, EmptyParams{}, "Reload marketplaces and invalidate cached catalogs. The hub sends an empty object for store changes, including directory refreshes. Updating only the timestamp on an unchanged Git checkout sends nothing."},
	{NotifyEvenerPluginUpdated, EmptyParams{}, "Reload the installed list and component inventories. The hub sends an empty object for installation registry changes, including marketplace renames."},
	{NotifyEvenerNoticesChanged, NoticesListResponse{}, "Hub-derived: the hub's notices changed (a notice appeared, cleared, or its session count moved); carries the whole new list, as evener/notices/list returns it. Hub-originated; never sent by daemons."},
	{NotifyEvenerHubScheduleUpdated, EmptyParams{}, "Hub-derived: a scheduled job definition or its run state changed; open Schedules panes refresh immediately. Hub-originated; never sent by daemons."},
	{NotifyEvenerThreadResync, ThreadResyncParams{}, "Hub-originated hint asking clients to re-read one thread after relay recovery or a hub-owned setting change."},
	{NotifyEvenerThreadActivityChanged, SessionActivityChangedParams{}, "Scoped activity invalidation; clients revalidate the named observed resources for the addressed session."},
	{NotifyEvenerTaskUpdated, TaskUpdatedParams{}, "The session's task-list outcome counts (total/done/cancelled/remaining) changed."},
	{NotifyEvenerGoalUpdated, GoalUpdatedParams{}, "The session's complete structured goal state changed; null clears it."},
	{NotifyEvenerNotesUpdated, NotesUpdatedParams{}, "The session's shared-notes whiteboards changed."},
	{NotifyEvenerUrlsUpdated, UrlsUpdatedParams{}, "The session's shared-notes URL list changed."},
	{NotifyEvenerSandboxEscalationRequested, SandboxEscalationRequested{}, "A harness-raised, human-gated sandbox-exemption approval card (M7); the tool-exec goroutine blocks until answered via `evener/sandbox/escalation/resolve`."},
	{NotifyEvenerSandboxEscalationResolved, SandboxEscalationResolved{}, "A previously-raised sandbox escalation left the pending set — resolved, turn-interrupted, or cleared by session close (M7); every OTHER subscribed client clears its now-stale copy of the card."},
	{NotifyEvenerACPPermissionsChanged, ACPPermissionsChangedParams{}, "Replace the pending ACP permission cards for this thread."},
	{NotifyEvenerSettingsTranscriptDisplayChanged, TranscriptDisplayChangedParams{}, "Broadcast after a transcript-display default changes; carries the layout, revision, and canonical configuration."},
	{NotifyEvenerSettingsSpeechChanged, SpeechSettings{}, "Broadcast after the Hub dictation selection changes."},
	{NotifyEvenerSettingsKeybindingsChanged, KeybindingsOverrides{}, "Broadcast after the user keybinding overrides change; carries the revision and canonical rules."},
	{NotifyEvenerSettingsAgentsDocChanged, AgentsDocResponse{}, "Broadcast after the personal AGENTS.md is written; carries the new path, existence, and content."},
	{NotifyEvenerHostNotification, HostNotificationParams{}, "Re-emits one host-owned config notification to the controller's browser clients tagged with the source host (component 07a); local notifications keep their unwrapped methods. This is the Go-side fan-out contract: the client-side unwrapping into host-scoped stores is component 07b, and no Go-side consumer exists here."},
	{NotifyHistoryUpdated, HistoryUpdatedParams{}, "The full current form of every item and turn whose recorded entries changed."},
	{NotifyOverlayUpserted, OverlayUpsertedParams{}, "One overlay item (a stream, preview, running tool, or notice) was created or replaced."},
	{NotifyOverlayDelta, OverlayDeltaParams{}, "An incremental chunk appended to one overlay item's text or output."},
	{NotifyOverlayReset, OverlayResetParams{}, "Discard a stream's in-progress overlay item; a retry replaces it."},
	{NotifyOverlayEnd, OverlayEndParams{}, "A round's overlay state is final and about to be replaced by recorded history."},
}
