package appsource

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appitempaging"
	"primeradiant.com/evener/rendezvous"
)

type Source interface {
	ID() string
	ListThreads(context.Context, appwire.ThreadListParams) (appwire.ThreadListResponse, error)
	ReadThread(context.Context, appwire.ThreadReadParams) (appwire.ThreadReadResponse, error)
	ListTurns(context.Context, appwire.ThreadTurnsListParams) (appwire.ThreadTurnsListResponse, error)
	StartThread(context.Context, appwire.ThreadStartParams) (appwire.ThreadStartResponse, error)
	ResumeThread(context.Context, appwire.ThreadResumeParams) (appwire.ThreadResumeResponse, error)
	ForkThread(context.Context, appwire.ThreadForkParams) (appwire.ThreadForkResponse, error)
	StartTurn(context.Context, appwire.TurnStartParams) (appwire.TurnStartResponse, error)
	SteerTurn(context.Context, appwire.TurnSteerParams) (appwire.TurnSteerResponse, error)
	ResolveSandboxEscalation(context.Context, appwire.SandboxEscalationResolveParams) error
	InterruptTurn(context.Context, appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error)
	QueueTurn(context.Context, appwire.TurnQueueParams) (appwire.TurnQueueResponse, error)
	DrainAsSteer(context.Context, appwire.TurnDrainAsSteerParams) (appwire.TurnDrainAsSteerResponse, error)
	PromoteQueuedAsSteer(context.Context, appwire.TurnPromoteQueuedAsSteerParams) (appwire.TurnPromoteQueuedAsSteerResponse, error)
	CancelQueued(context.Context, appwire.TurnCancelQueuedParams) (appwire.TurnCancelQueuedResponse, error)
	CompactThread(context.Context, appwire.ThreadCompactStartParams) error
	ShutdownThread(context.Context, appwire.ThreadShutdownParams) error
	SetThreadModel(context.Context, appwire.ThreadModelSetParams) error
	SetThreadReasoningEffort(context.Context, appwire.ThreadReasoningEffortSetParams) error
	SetThreadVisionModel(context.Context, appwire.ThreadVisionModelSetParams) error
	SetThreadName(context.Context, appwire.ThreadNameSetParams) error
	GoalSet(context.Context, appwire.GoalSetParams) (appwire.GoalSetResponse, error)
	NotesHumanSet(context.Context, appwire.NotesHumanSetParams) (appwire.NotesHumanSetResponse, error)
	UrlsRemove(context.Context, appwire.UrlsRemoveParams) (appwire.UrlsRemoveResponse, error)
	ClearThread(context.Context, appwire.ThreadClearParams) (appwire.ThreadClearResponse, error)
	ListModels(context.Context, appwire.ModelListParams) (appwire.ModelListResponse, error)
	ListTasks(context.Context, appwire.TaskListParams) (appwire.TaskListResponse, error)
	ListJobs(context.Context, appwire.JobsListParams) (appwire.JobsListResponse, error)
	ThreadActivityRead(context.Context, appwire.SessionActivityReadParams) (appwire.SessionActivitySummary, error)
	ThreadDelegatesList(context.Context, appwire.SessionActivityListParams) (appwire.SessionDelegatesResponse, error)
	ThreadJobsList(context.Context, appwire.SessionActivityListParams) (appwire.SessionJobsResponse, error)
	ThreadWatchesList(context.Context, appwire.SessionActivityListParams) (appwire.SessionWatchesResponse, error)

	JobOutput(context.Context, appwire.JobsOutputParams) (appwire.JobsOutputResponse, error)
	JobGet(context.Context, appwire.JobsGetParams) (appwire.JobsGetResponse, error)
	SubscribeThread(context.Context, appwire.ThreadReadParams) (<-chan appwire.Notification, error)
}

// ThreadSearchSource is implemented by a source whose ListThreads applies the
// request's SearchTerm itself, so the controller must not repeat the text
// filter over rows that may carry only a bounded title.
type ThreadSearchSource interface {
	ThreadListSearches() bool
}

// ItemCandidateResult is the private source-to-hub item page contract. The
// candidate window is positioned and chronological; cursor identity is kept
// outside the public AppWire response.
type ItemCandidateResult struct {
	Candidates appitempaging.TranscriptItemWindow
	Identity   appitempaging.CursorIdentity
	Exhausted  bool
	// WithheldTurns is how many turns the source's bounded transfer did not
	// deliver, beyond the candidates above. FirstWithheldTurnID and
	// LastWithheldTurnID name its chronological edges when the source named
	// them.
	WithheldTurns       int
	FirstWithheldTurnID string
	LastWithheldTurnID  string
	// History is the identity of the history read the candidates came from.
	History HistoryIdentity
}

// HistoryIdentity is what a history read was projected under: what the
// client merges a page by or replaces its history with. The hub's own cursor
// identity is separate and rotates by its own rule.
type HistoryIdentity struct {
	BootGeneration        string
	Epoch                 uint64
	Snapshot              *appwire.SnapshotIdentity
	Authoritative         bool
	ServingFacts          *appwire.HistoryServingFacts
	LatestExecutionTurnID string
}

// ReadHistoryIdentity is the history identity a thread/read response carries.
func ReadHistoryIdentity(response appwire.ThreadReadResponse) HistoryIdentity {
	return HistoryIdentity{BootGeneration: response.BootGeneration, Epoch: response.Epoch, Snapshot: response.Snapshot, Authoritative: response.Authoritative, ServingFacts: response.ServingFacts, LatestExecutionTurnID: response.LatestExecutionTurnID}
}

// PageHistoryIdentity is the history identity a thread/turns/list page carries.
func PageHistoryIdentity(response appwire.ThreadTurnsListResponse) HistoryIdentity {
	return HistoryIdentity{BootGeneration: response.BootGeneration, Epoch: response.Epoch, Snapshot: response.Snapshot, Authoritative: response.Authoritative, ServingFacts: response.ServingFacts, LatestExecutionTurnID: response.LatestExecutionTurnID}
}

// StampPage gives a page the hub packed the history identity it came from.
func (h HistoryIdentity) StampPage(response appwire.ThreadTurnsListResponse) appwire.ThreadTurnsListResponse {
	response.BootGeneration = h.BootGeneration
	response.Epoch = h.Epoch
	response.Snapshot = h.Snapshot
	response.Authoritative = h.Authoritative
	response.ServingFacts = h.ServingFacts
	response.LatestExecutionTurnID = h.LatestExecutionTurnID
	return response
}

// DelegateStopSource is a source that can end one subagent's run at the
// user's request (evener/delegate/stop, S6). The local daemon source and the
// remote hub source implement it; a source without it answers Unavailable,
// and a client keeps asking the coordinator instead.
type DelegateStopSource interface {
	StopDelegate(context.Context, appwire.DelegateStopParams) (appwire.DelegateStopResponse, error)
}

// MutationStatusSource forwards evener/mutation/status to the target that owns
// the session: the live local daemon or the remote hub. A source without it has
// no live journal to ask, so a caller falls back to the session's persisted
// store for a local session and reports unavailability otherwise.
type MutationStatusSource interface {
	MutationStatus(context.Context, appwire.MutationStatusParams) (appwire.MutationStatusResponse, error)
}

// JobStopSource forwards the two typed human job_stop modes to their owner.
type JobStopSource interface {
	StopJob(context.Context, appwire.SessionStopRequest) (appwire.SessionStopResponse, error)
}

// PeerHubJobStopSource is a JobStopSource whose StopJob forwards into a
// peer hub's session control instead of the owning daemon's job-stop owner.
// The receiving control validates the request against the session its ref
// addresses, so the forwarded request must keep the ADDRESSED session's ref:
// a stop rewritten to the root arrives there as a descendant-owned job read
// against the root, and the peer control refuses it as not owned by the
// addressed session. The local daemon source is not a peer: its daemon
// requires the root ref as the mutation target.
type PeerHubJobStopSource interface {
	JobStopSource
	// StopsJobsThroughPeerControl marks StopJob as forwarding into a peer
	// hub's session control.
	StopsJobsThroughPeerControl() bool
}

// ItemCandidateSource exposes positioned item candidates alongside the source
// methods used by ordinary callers.
type ItemCandidateSource interface {
	ReadItemCandidates(context.Context, appwire.ThreadReadParams) (ItemCandidateResult, error)
	ListItemCandidates(context.Context, appwire.ThreadTurnsListParams) (ItemCandidateResult, error)
}

// HistoryItemsFetcher hydrates full projected items at explicit transcript
// positions from one history incarnation.
type HistoryItemsFetcher interface {
	FetchHistoryItems(context.Context, appwire.ThreadHistoryItemsFetchParams) (appwire.ThreadHistoryItemsFetchResponse, error)
}

// outlineUnsupportedForPeer reports whether a peer that does not advertise
// HistoryOutlineV1 was asked for an outline view.
func outlineUnsupportedForPeer(features appwire.FeatureSet, itemsView string) bool {
	return itemsView == appwire.ItemsViewOutline && !features.HistoryOutlineV1
}

// clampLegacyItemLimit keeps a non-outline page on a peer without
// HistoryOutlineV1 within the legacy full-view page size.
func clampLegacyItemLimit(features appwire.FeatureSet, limit int) int {
	if !features.HistoryOutlineV1 && limit > appwire.TranscriptItemPageLimit {
		return appwire.TranscriptItemPageLimit
	}
	return limit
}

// ItemReadCandidateSource converts the already-materialized result of an
// item-mode thread/read into the private candidate contract. Implementations
// must not issue another transcript read: this seam exists so the hub can keep
// source-owned cursor identity while packing and enriching the first response.
type ItemReadCandidateSource interface {
	ItemCandidatesFromRead(context.Context, appwire.ThreadReadParams, appwire.ThreadReadResponse) (ItemCandidateResult, error)
}

// CachedThreadCapabilitySource exposes the last capability probe attached to
// the exact lane that will serve a read. known is false until a probe has
// answered; callers must not substitute the source's fallback list policy.
type CachedThreadCapabilitySource interface {
	CachedThreadCapabilities(ref, threadID string) (capabilities appwire.ThreadCapabilities, known bool)
}

// ThreadStartIdempotencySource reports whether an attached source supports
// keyed thread/start deduplication without dialing.
type ThreadStartIdempotencySource interface {
	ThreadStartIdempotencySupportedIfAttached() bool
}

// LegacyPageCandidateSource converts one already-materialized legacy page
// without following its native cursor or consulting a retained full snapshot.
// Hub compatibility uses this seam because its contract is exactly one page.
type LegacyPageCandidateSource interface {
	ItemCandidatesFromLegacyPage(context.Context, appwire.ThreadReadParams, appwire.ThreadReadResponse) (ItemCandidateResult, error)
}

func (s *LocalDaemonSource) CachedThreadCapabilities(ref, threadID string) (appwire.ThreadCapabilities, bool) {
	entry, err := s.localEntryForRefMode(ref, threadID, true)
	if err != nil || !entry.CapabilitiesKnown {
		return appwire.ThreadCapabilities{}, false
	}
	return entry.Capabilities, true
}

func (s *LocalDaemonSource) ItemCandidatesFromLegacyPage(
	ctx context.Context,
	params appwire.ThreadReadParams,
	response appwire.ThreadReadResponse,
) (ItemCandidateResult, error) {
	if err := ctx.Err(); err != nil {
		return ItemCandidateResult{}, err
	}
	resolved, err := s.resolveLocalDaemonItemThread(params.Ref, params.ThreadID)
	if err != nil {
		return ItemCandidateResult{}, err
	}
	candidates, err := localDaemonInitialItemCandidates(response)
	if err != nil {
		return ItemCandidateResult{}, err
	}
	if err := appitempaging.ValidateCandidates(candidates); err != nil {
		return ItemCandidateResult{}, err
	}
	incarnation := localDaemonItemDaemonIdentity(resolved.entry)
	if response.Snapshot != nil && response.Snapshot.Incarnation != "" {
		incarnation = response.Snapshot.Incarnation
	}
	return ItemCandidateResult{
		Candidates: appitempaging.TranscriptItemWindow{Candidates: candidates},
		Identity: appitempaging.CursorIdentity{
			ThreadRef: resolved.pagingRef, Incarnation: incarnation, ProjectionVersion: localDaemonItemCursorProjectionVersion,
		},
		Exhausted: response.OlderCursor == "",
		History:   ReadHistoryIdentity(response),
	}, nil
}

func (s *LocalDaemonSource) ItemCandidatesFromRead(
	ctx context.Context,
	params appwire.ThreadReadParams,
	response appwire.ThreadReadResponse,
) (ItemCandidateResult, error) {
	if err := ctx.Err(); err != nil {
		return ItemCandidateResult{}, err
	}
	resolved, err := s.resolveLocalDaemonItemThread(params.Ref, params.ThreadID)
	if err != nil {
		return ItemCandidateResult{}, err
	}
	candidates, err := localDaemonInitialItemCandidates(response)
	if err != nil {
		return ItemCandidateResult{}, err
	}
	if err := appitempaging.ValidateCandidates(candidates); err != nil {
		return ItemCandidateResult{}, err
	}
	if params.ItemsView == appwire.ItemsViewOutline {
		return shapeOutlineReadCandidates(params, response, candidates, appitempaging.CursorIdentity{
			ThreadRef:         resolved.pagingRef,
			ProjectionVersion: localDaemonItemCursorProjectionVersion,
		})
	}
	if params.TurnWindow != nil {
		cursorIncarnation := localDaemonItemDaemonIdentity(resolved.entry)
		if response.Snapshot != nil && response.Snapshot.Incarnation != "" {
			cursorIncarnation = response.Snapshot.Incarnation
		}
		if sourceIncarnation, ok := params.SourceIncarnation(cursorIncarnation, params.ItemLimit); ok {
			cursorIncarnation = sourceIncarnation
		}
		// A bounded transfer page that names withheld turns is not the end of
		// the window: the packer must report the rest and resume at them.
		exhausted := response.OlderCursor == ""
		if response.Window != nil && response.Window.WithheldTurns > 0 {
			exhausted = false
		}
		withheldTurns, firstWithheldTurnID, lastWithheldTurnID := 0, "", ""
		if response.Window != nil {
			withheldTurns = response.Window.WithheldTurns
			firstWithheldTurnID = response.Window.FirstWithheldTurnID
			lastWithheldTurnID = response.Window.LastWithheldTurnID
		}
		return ItemCandidateResult{
			Candidates: appitempaging.TranscriptItemWindow{Candidates: candidates},
			Identity: appitempaging.CursorIdentity{
				ThreadRef:         resolved.pagingRef,
				Incarnation:       cursorIncarnation,
				ProjectionVersion: localDaemonItemCursorProjectionVersion,
			},
			Exhausted:           exhausted,
			WithheldTurns:       withheldTurns,
			FirstWithheldTurnID: firstWithheldTurnID,
			LastWithheldTurnID:  lastWithheldTurnID,
			History:             ReadHistoryIdentity(response),
		}, nil
	}
	unlock := s.itemPagingLocks.lock(resolved.pagingRef)
	defer unlock()
	if err := ctx.Err(); err != nil {
		return ItemCandidateResult{}, err
	}
	daemonIdentity := localDaemonItemDaemonIdentity(resolved.entry)
	previous, exists := s.itemSnapshots.peek(resolved.pagingRef)
	incarnation := previous.Incarnation
	observed := candidates
	complete := response.OlderCursor == ""
	// A bounded window alone cannot authenticate a formerly complete prefix,
	// even when it overlaps the retained tail. Follow its actual continuation,
	// but only across a short hidden prefix: the walk costs one daemon round
	// trip per page, so the read's paging cost stays bounded no matter how long
	// the transcript is. Past the cap the retained span is dropped and identity
	// rotates once, which turns a cursor naming it into a typed stale error
	// instead of a silently reused incarnation, while the daemon's bounded page
	// is still served and stored.
	hiddenPrefix := exists && previous.SourceIdentity == daemonIdentity && previous.Prefix && !complete
	hiddenPrefixUnverified := false
	if hiddenPrefix {
		observed, complete, err = s.localDaemonHiddenPrefix(ctx, resolved, params.ItemsView, response.OlderCursor, candidates, previous.ItemCount)
		if err != nil {
			return ItemCandidateResult{}, err
		}
		hiddenPrefixUnverified = !complete
	}
	next, extends, err := s.advanceLocalDaemonItemSnapshot(ctx, resolved, params.ItemsView, previous, observed, complete)
	if err != nil {
		return ItemCandidateResult{}, err
	}
	rotated := hiddenPrefixUnverified || !exists || incarnation == "" || previous.ThreadRef != resolved.pagingRef || previous.SourceIdentity != daemonIdentity || !extends
	if !rotated {
		if response.OlderCursor == "" {
			// The shared advance proved both the retained span and native history
			// before replacing a bounded observation with this complete snapshot.
			next.NativeCursor = ""
		} else if previous.NativeCursor == "" {
			next.NativeCursor = response.OlderCursor
		} else {
			if len(candidates) == 0 {
				return ItemCandidateResult{}, appwire.TranscriptItemCursorStale()
			}
			previousNativeCursor, err := appitempaging.RebaseCursor(previous.NativeCursor, candidates[0].Position)
			if err != nil {
				return ItemCandidateResult{}, err
			}
			responseNativeCursor, err := appitempaging.RebaseCursor(response.OlderCursor, candidates[0].Position)
			if err != nil {
				return ItemCandidateResult{}, err
			}
			rotated = previousNativeCursor != responseNativeCursor
			if !rotated {
				next.NativeCursor = previous.NativeCursor
			}
		}
	}
	if rotated {
		incarnation = fmt.Sprintf("local-daemon-incarnation-%d", localDaemonItemIncarnationSequence.Add(1))
		next = itemSnapshotStateForCandidates(resolved.pagingRef, incarnation, daemonIdentity, observed, complete)
		next.NativeCursor = response.OlderCursor
	}
	next.ThreadRef = resolved.pagingRef
	next.Incarnation = incarnation
	next.SourceIdentity = daemonIdentity
	if err := ctx.Err(); err != nil {
		return ItemCandidateResult{}, err
	}
	if err := s.itemSnapshots.putContext(ctx, resolved.pagingRef, next); err != nil {
		return ItemCandidateResult{}, err
	}
	return ItemCandidateResult{
		// The daemon cursor has its own identity. Exhausted retains its truth, but
		// the hub mints a source-owned cursor from Identity below.
		Candidates: appitempaging.TranscriptItemWindow{Candidates: candidates},
		Identity: appitempaging.CursorIdentity{
			ThreadRef:         resolved.pagingRef,
			Incarnation:       incarnation,
			ProjectionVersion: localDaemonItemCursorProjectionVersion,
		},
		Exhausted: response.OlderCursor == "",
		History:   ReadHistoryIdentity(response),
	}, nil
}

const localDaemonItemCursorProjectionVersion uint16 = 1

// shapeOutlineReadCandidates serves one stateless outline page from an
// already-materialized read. The caller supplies the validated candidates and
// the source-specific identity key; the snapshot incarnation is the fence and
// the native cursor only answers whether older history exists.
func shapeOutlineReadCandidates(
	params appwire.ThreadReadParams,
	response appwire.ThreadReadResponse,
	candidates []appitempaging.TranscriptItemCandidate,
	identity appitempaging.CursorIdentity,
) (ItemCandidateResult, error) {
	if response.Snapshot == nil || response.Snapshot.Incarnation == "" {
		return ItemCandidateResult{}, appwire.TranscriptItemCursorStale()
	}
	itemLimit, err := appwire.NormalizeTranscriptItemLimitForView(params.ItemLimit, appwire.ItemsViewOutline)
	if err != nil {
		return ItemCandidateResult{}, err
	}
	selected, hasOlder, err := appitempaging.SelectCandidatesForView(candidates, nil, itemLimit, appwire.ItemsViewOutline)
	if err != nil {
		return ItemCandidateResult{}, err
	}
	identity.Incarnation = response.Snapshot.Incarnation
	hasOlder = hasOlder || response.OlderCursor != ""
	window := appitempaging.TranscriptItemWindow{Candidates: selected}
	if hasOlder && len(selected) > 0 {
		window.OlderCursor, err = appitempaging.EncodeCursor(identity, selected[0].Position)
		if err != nil {
			return ItemCandidateResult{}, err
		}
	}
	return ItemCandidateResult{
		Candidates: window,
		Identity:   identity,
		Exhausted:  !hasOlder,
		History:    ReadHistoryIdentity(response),
	}, nil
}

var localDaemonItemIncarnationSequence atomic.Uint64

type localDaemonItemSnapshot struct {
	Candidates []appitempaging.TranscriptItemCandidate
	state      itemSnapshotState
	history    HistoryIdentity
}

// ReadItemCandidates reads the daemon's authenticated bounded item view and
// projects it into the private positioned-candidate source contract.
// The daemon's native item cursor is intentionally never exposed to the hub:
// the source owns the identity and validates every continuation against its
// current snapshot.
func (s *LocalDaemonSource) ReadItemCandidates(ctx context.Context, params appwire.ThreadReadParams) (ItemCandidateResult, error) {
	if err := ctx.Err(); err != nil {
		return ItemCandidateResult{}, err
	}
	resolved, err := s.resolveLocalDaemonItemThread(params.Ref, params.ThreadID)
	if err != nil {
		return ItemCandidateResult{}, err
	}
	unlock := s.itemPagingLocks.lock(resolved.pagingRef)
	defer unlock()
	if err := ctx.Err(); err != nil {
		return ItemCandidateResult{}, err
	}

	itemLimit, err := appwire.NormalizeTranscriptItemLimitForView(params.ItemLimit, params.ItemsView)
	if err != nil {
		return ItemCandidateResult{}, err
	}
	snapshot, err := s.refreshLocalDaemonItemSnapshot(ctx, resolved, params.ItemsView, itemLimit)
	if err != nil {
		return ItemCandidateResult{}, err
	}
	identity := localDaemonItemSnapshotIdentity(snapshot)
	selected, hasOlder, err := appitempaging.SelectCandidatesForView(snapshot.Candidates, nil, itemLimit, params.ItemsView)
	if err != nil {
		return ItemCandidateResult{}, err
	}
	window := appitempaging.TranscriptItemWindow{Candidates: selected}
	hasOlder = hasOlder || snapshot.state.NativeCursor != ""
	if hasOlder && len(selected) > 0 {
		window.OlderCursor, err = appitempaging.EncodeCursor(identity, selected[0].Position)
		if err != nil {
			return ItemCandidateResult{}, err
		}
	}
	if err := s.itemSnapshots.putContext(ctx, resolved.pagingRef, snapshot.state); err != nil {
		return ItemCandidateResult{}, err
	}
	return ItemCandidateResult{Candidates: window, Identity: identity, Exhausted: !hasOlder, History: snapshot.history}, nil
}

// localDaemonOutlineListItemCandidates continues an outline page from the
// cursor's incarnation and boundary against one daemon page.
func (s *LocalDaemonSource) localDaemonOutlineListItemCandidates(
	ctx context.Context,
	resolved localDaemonItemThread,
	params appwire.ThreadTurnsListParams,
) (ItemCandidateResult, error) {
	return shapeOutlineListCandidates(params, appitempaging.CursorIdentity{
		ThreadRef:         resolved.pagingRef,
		ProjectionVersion: localDaemonItemCursorProjectionVersion,
	}, func(before *appwire.ThreadItemPosition, itemLimit int) (appwire.ThreadTurnsListResponse, error) {
		return s.ListTurns(ctx, appwire.ThreadTurnsListParams{
			Ref:       resolved.routeRef,
			ThreadID:  resolved.threadID,
			Before:    before,
			ItemsView: appwire.ItemsViewOutline,
			ItemLimit: itemLimit,
		})
	}, localDaemonItemCandidates)
}

// shapeOutlineListCandidates continues a stateless outline page with one page
// fetch, fenced by the cursor's incarnation. Neither source retains the page's
// own continuation cursor: it only tells this page whether older history
// remains.
func shapeOutlineListCandidates(
	params appwire.ThreadTurnsListParams,
	identity appitempaging.CursorIdentity,
	fetch func(*appwire.ThreadItemPosition, int) (appwire.ThreadTurnsListResponse, error),
	candidatesFrom func([]appwire.Turn) ([]appitempaging.TranscriptItemCandidate, error),
) (ItemCandidateResult, error) {
	itemLimit, err := appwire.NormalizeTranscriptItemLimitForView(params.ItemLimit, appwire.ItemsViewOutline)
	if err != nil {
		return ItemCandidateResult{}, err
	}
	var before *appwire.ThreadItemPosition
	expectedIncarnation := ""
	if params.Cursor != "" {
		decoded, incarnation, err := appitempaging.DecodeCursorForRef(params.Cursor, identity.ThreadRef)
		if err != nil {
			return ItemCandidateResult{}, err
		}
		before, expectedIncarnation = &decoded, incarnation
	} else {
		before = params.Before
	}
	response, err := fetch(before, itemLimit)
	if err != nil {
		return ItemCandidateResult{}, err
	}
	if err := appwire.ValidateThreadTurnsListItemResponse(response); err != nil {
		return ItemCandidateResult{}, err
	}
	if response.Snapshot == nil || response.Snapshot.Incarnation == "" {
		return ItemCandidateResult{}, appwire.TranscriptItemCursorStale()
	}
	if expectedIncarnation != "" && response.Snapshot.Incarnation != expectedIncarnation {
		return ItemCandidateResult{}, appwire.TranscriptItemCursorStale()
	}
	candidates, err := candidatesFrom(response.Data)
	if err != nil {
		return ItemCandidateResult{}, err
	}
	if err := appitempaging.ValidateCandidates(candidates); err != nil {
		return ItemCandidateResult{}, err
	}
	// A stateless page holds only items older than the cursor, never the
	// cursor's own item, so the selection clips the page to the boundary
	// instead of re-validating that item's presence.
	if before != nil {
		candidates = appitempaging.CandidatesBefore(candidates, *before, len(candidates))
	}
	selected, hasOlder, err := appitempaging.SelectCandidatesForView(candidates, nil, itemLimit, appwire.ItemsViewOutline)
	if err != nil {
		return ItemCandidateResult{}, err
	}
	identity.Incarnation = response.Snapshot.Incarnation
	hasOlder = hasOlder || response.NextCursor != ""
	window := appitempaging.TranscriptItemWindow{Candidates: selected}
	if hasOlder && len(selected) > 0 {
		window.OlderCursor, err = appitempaging.EncodeCursor(identity, selected[0].Position)
		if err != nil {
			return ItemCandidateResult{}, err
		}
	}
	return ItemCandidateResult{
		Candidates: window,
		Identity:   identity,
		Exhausted:  !hasOlder,
		History:    PageHistoryIdentity(response),
	}, nil
}

// ListItemCandidates resolves a hub-owned cursor against the bounded native
// daemon snapshot retained by ItemCandidatesFromRead. The browser cursor is
// decoded against the hub identity, then its boundary is rebased onto the
// retained opaque daemon cursor. Native state lives in the bounded item snapshot
// cache, so eviction safely turns a continuation into a typed stale error.
func (s *LocalDaemonSource) ListItemCandidates(ctx context.Context, params appwire.ThreadTurnsListParams) (ItemCandidateResult, error) {
	if err := ctx.Err(); err != nil {
		return ItemCandidateResult{}, err
	}
	// A before beside a cursor moves the cursor's boundary, whoever calls.
	params, err := appitempaging.ApplyBefore(params)
	if err != nil {
		return ItemCandidateResult{}, err
	}
	resolved, err := s.resolveLocalDaemonItemThread(params.Ref, params.ThreadID)
	if err != nil {
		return ItemCandidateResult{}, err
	}
	if params.ItemsView == appwire.ItemsViewOutline {
		return s.localDaemonOutlineListItemCandidates(ctx, resolved, params)
	}
	unlock := s.itemPagingLocks.lock(resolved.pagingRef)
	defer unlock()
	if err := ctx.Err(); err != nil {
		return ItemCandidateResult{}, err
	}

	itemLimit, err := appwire.NormalizeTranscriptItemLimitForView(params.ItemLimit, params.ItemsView)
	if err != nil {
		return ItemCandidateResult{}, err
	}

	// A Before boundary with no cursor pages from a fresh snapshot, under its
	// identity: from the snapshot itself when it holds the whole thread, or
	// from its native cursor rebased onto the boundary. Two daemon reads at
	// most, the snapshot and the page.
	if params.Cursor == "" && params.Before != nil {
		snapshot, err := s.refreshLocalDaemonItemSnapshot(ctx, resolved, params.ItemsView, itemLimit)
		if err != nil {
			return ItemCandidateResult{}, err
		}
		if snapshot.state.NativeCursor == "" {
			if !snapshot.state.Prefix {
				return ItemCandidateResult{}, appwire.TranscriptItemCursorStale()
			}
			return s.localDaemonSnapshotWindow(ctx, resolved, snapshot, *params.Before, params.ItemsView, itemLimit)
		}
		if err := s.itemSnapshots.putContext(ctx, resolved.pagingRef, snapshot.state); err != nil {
			return ItemCandidateResult{}, err
		}
		return s.localDaemonNativeWindow(ctx, resolved, snapshot.state, localDaemonItemSnapshotIdentity(snapshot), *params.Before, params.ItemsView, itemLimit)
	}

	if params.Cursor == "" {
		snapshot, err := s.refreshLocalDaemonItemSnapshot(ctx, resolved, params.ItemsView, itemLimit)
		if err != nil {
			return ItemCandidateResult{}, err
		}
		identity := localDaemonItemSnapshotIdentity(snapshot)
		selected, hasOlder, err := appitempaging.SelectCandidatesForView(snapshot.Candidates, nil, itemLimit, params.ItemsView)
		if err != nil {
			return ItemCandidateResult{}, err
		}
		window := appitempaging.TranscriptItemWindow{Candidates: selected}
		hasOlder = hasOlder || snapshot.state.NativeCursor != ""
		if hasOlder && len(selected) > 0 {
			window.OlderCursor, err = appitempaging.EncodeCursor(identity, selected[0].Position)
			if err != nil {
				return ItemCandidateResult{}, err
			}
		}
		if err := s.itemSnapshots.putContext(ctx, resolved.pagingRef, snapshot.state); err != nil {
			return ItemCandidateResult{}, err
		}
		return ItemCandidateResult{Candidates: window, Identity: identity, Exhausted: !hasOlder, History: snapshot.history}, nil
	}

	state, ok := s.itemSnapshots.peek(resolved.pagingRef)
	daemonIdentity := localDaemonItemDaemonIdentity(resolved.entry)
	if !ok || state.ThreadRef != resolved.pagingRef || state.Incarnation == "" || state.SourceIdentity != daemonIdentity {
		return ItemCandidateResult{}, appwire.TranscriptItemCursorStale()
	}
	if state.NativeCursor == "" {
		if !state.Prefix {
			return ItemCandidateResult{}, appwire.TranscriptItemCursorStale()
		}
		snapshot, err := s.refreshLocalDaemonItemSnapshot(ctx, resolved, params.ItemsView, itemLimit)
		if err != nil {
			return ItemCandidateResult{}, err
		}
		before, err := appitempaging.DecodeCursor(params.Cursor, localDaemonItemSnapshotIdentity(snapshot))
		if err != nil {
			return ItemCandidateResult{}, err
		}
		return s.localDaemonSnapshotWindow(ctx, resolved, snapshot, before, params.ItemsView, itemLimit)
	}
	identity := appitempaging.CursorIdentity{
		ThreadRef:         state.ThreadRef,
		Incarnation:       state.Incarnation,
		ProjectionVersion: localDaemonItemCursorProjectionVersion,
	}
	before, err := appitempaging.DecodeCursor(params.Cursor, identity)
	if err != nil {
		return ItemCandidateResult{}, err
	}
	return s.localDaemonNativeWindow(ctx, resolved, state, identity, before, params.ItemsView, itemLimit)
}

// localDaemonSnapshotWindow is the page before a boundary out of a snapshot
// that holds the whole thread, retained for the next page.
func (s *LocalDaemonSource) localDaemonSnapshotWindow(ctx context.Context, resolved localDaemonItemThread, snapshot localDaemonItemSnapshot, before appwire.ThreadItemPosition, itemsView string, itemLimit int) (ItemCandidateResult, error) {
	identity := localDaemonItemSnapshotIdentity(snapshot)
	selected, hasOlder, err := appitempaging.SelectCandidatesForView(snapshot.Candidates, &before, itemLimit, itemsView)
	if err != nil {
		return ItemCandidateResult{}, err
	}
	window := appitempaging.TranscriptItemWindow{Candidates: selected}
	if hasOlder && len(selected) > 0 {
		window.OlderCursor, err = appitempaging.EncodeCursor(identity, selected[0].Position)
		if err != nil {
			return ItemCandidateResult{}, err
		}
	}
	if err := s.itemSnapshots.putContext(ctx, resolved.pagingRef, snapshot.state); err != nil {
		return ItemCandidateResult{}, err
	}
	return ItemCandidateResult{Candidates: window, Identity: identity, Exhausted: !hasOlder, History: snapshot.history}, nil
}

// localDaemonNativeWindow is the page before a boundary from the daemon, its
// retained native cursor rebased onto the boundary.
func (s *LocalDaemonSource) localDaemonNativeWindow(ctx context.Context, resolved localDaemonItemThread, state itemSnapshotState, identity appitempaging.CursorIdentity, before appwire.ThreadItemPosition, itemsView string, itemLimit int) (ItemCandidateResult, error) {
	nativeCursor, err := appitempaging.RebaseCursor(state.NativeCursor, before)
	if err != nil {
		return ItemCandidateResult{}, err
	}
	response, err := s.ListTurns(ctx, appwire.ThreadTurnsListParams{
		Ref:       resolved.routeRef,
		ThreadID:  resolved.threadID,
		Cursor:    nativeCursor,
		ItemsView: itemsView,
		ItemLimit: itemLimit,
	})
	if err != nil {
		return ItemCandidateResult{}, err
	}
	if err := appwire.ValidateThreadTurnsListItemResponse(response); err != nil {
		return ItemCandidateResult{}, err
	}
	candidates, err := localDaemonItemCandidates(response.Data)
	if err != nil {
		return ItemCandidateResult{}, err
	}
	if err := appitempaging.ValidateCandidates(candidates); err != nil {
		return ItemCandidateResult{}, err
	}
	if response.NextCursor != "" {
		if len(candidates) == 0 {
			return ItemCandidateResult{}, appwire.TranscriptItemCursorStale()
		}
		boundary := candidates[0].Position
		requestCanonical, err := appitempaging.RebaseCursor(nativeCursor, boundary)
		if err != nil {
			return ItemCandidateResult{}, err
		}
		nextCanonical, err := appitempaging.RebaseCursor(response.NextCursor, boundary)
		if err != nil {
			return ItemCandidateResult{}, err
		}
		// The request boundary may differ from the returned page boundary;
		// the latter must canonically name the returned page's first item.
		if requestCanonical != nextCanonical || nextCanonical != response.NextCursor {
			return ItemCandidateResult{}, appwire.TranscriptItemCursorStale()
		}
	}
	// Nothing precedes the boundary (the transcript's first item): an empty,
	// exhausted page, as the daemon itself answers.
	if len(candidates) == 0 && response.NextCursor == "" {
		if err := s.itemSnapshots.putContext(ctx, resolved.pagingRef, state); err != nil {
			return ItemCandidateResult{}, err
		}
		return ItemCandidateResult{Identity: identity, Exhausted: true, History: PageHistoryIdentity(response)}, nil
	}
	selected := appitempaging.CandidatesBefore(candidates, before, itemLimit)
	if len(selected) == 0 {
		return ItemCandidateResult{}, appwire.TranscriptItemCursorStale()
	}
	if response.NextCursor != "" {
		state.NativeCursor = response.NextCursor
	}
	if err := s.itemSnapshots.putContext(ctx, resolved.pagingRef, state); err != nil {
		return ItemCandidateResult{}, err
	}
	return ItemCandidateResult{
		Candidates: appitempaging.TranscriptItemWindow{Candidates: selected},
		Identity:   identity,
		Exhausted:  response.NextCursor == "",
		History:    PageHistoryIdentity(response),
	}, nil
}

// localDaemonHiddenPrefixMaxPages bounds the hidden-prefix walk a live read
// performs. The walk authenticates a formerly complete span that a bounded page
// hid, at one daemon round trip per page. A session that grew past a page or two
// is the case worth authenticating, because its retained cursors still name
// history a client may hold; a longer span costs more than the reconstruction is
// worth, and the caller rotates identity so those cursors go stale instead.
const localDaemonHiddenPrefixMaxPages = 4

// localDaemonHiddenAdvanceExtraPages covers the visible page an advance walk
// re-reads. A bounded-to-complete advance starts at the retained span's last
// item, not at the daemon page's own boundary, so its walk spans the hidden
// prefix plus the page the read is serving. Every session the prefix walk
// authenticates must also pass the advance walk, which therefore reaches at
// least one page further back: two pages leaves room for the page itself plus
// one older boundary page.
const localDaemonHiddenAdvanceExtraPages = 2

// localDaemonHiddenPrefix walks at most localDaemonHiddenPrefixMaxPages pages of
// hidden history. It reports complete=false, with no error, when the prefix is
// longer than that, and then returns the candidates it was given: the caller
// serves that page under a rotated snapshot identity rather than paying for the
// rest of the transcript on every read, and the rotated state carries the page's
// extent so the next read extends it instead of rotating again. A prefix within
// the bound comes back fully authenticated with complete=true.
func (s *LocalDaemonSource) localDaemonHiddenPrefix(ctx context.Context, resolved localDaemonItemThread, itemsView, nativeCursor string, current []appitempaging.TranscriptItemCandidate, remaining int) ([]appitempaging.TranscriptItemCandidate, bool, error) {
	if nativeCursor == "" {
		return current, true, nil
	}
	history, complete, err := s.localDaemonHiddenHistory(ctx, resolved, itemsView, nativeCursor, current, remaining, localDaemonHiddenPrefixMaxPages)
	if err != nil {
		return nil, false, err
	}
	if !complete {
		return current, false, nil
	}
	return history, complete, nil
}

// localDaemonHiddenHistory reconstructs chronological history to the native
// beginning. Counts alone cannot identify an anchored prefix across an append gap.
// maxPages bounds the walk; zero means no bound. It reports complete=false when
// the walk stopped at that bound with pages still to read.
func (s *LocalDaemonSource) localDaemonHiddenHistory(ctx context.Context, resolved localDaemonItemThread, itemsView, nativeCursor string, current []appitempaging.TranscriptItemCandidate, remaining, maxPages int) ([]appitempaging.TranscriptItemCandidate, bool, error) {
	pages := [][]appitempaging.TranscriptItemCandidate{current}
	count := len(current)
	seen := make(map[string]bool)
	read := 0
	for nativeCursor != "" {
		if maxPages > 0 && read >= maxPages {
			return nil, false, nil
		}
		read++
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		if seen[nativeCursor] {
			return nil, false, errors.New("local daemon hidden item prefix cursor cycle detected")
		}
		seen[nativeCursor] = true
		response, err := s.ListTurns(ctx, appwire.ThreadTurnsListParams{Ref: resolved.routeRef, ThreadID: resolved.threadID, Cursor: nativeCursor, ItemsView: itemsView, ItemLimit: min(max(remaining, 1), appwire.TranscriptItemPageLimit)})
		if err != nil {
			return nil, false, err
		}
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		if err := appwire.ValidateThreadTurnsListItemResponse(response); err != nil {
			return nil, false, err
		}
		candidates, err := localDaemonItemCandidates(response.Data)
		if err != nil {
			return nil, false, err
		}
		if err := appitempaging.ValidateCandidates(candidates); err != nil {
			return nil, false, err
		}
		if len(candidates) == 0 {
			return nil, false, errors.New("local daemon hidden item prefix continuation made no progress")
		}
		// Require strict backward progress, including across the current window.
		newer := pages[len(pages)-1]
		if len(newer) > 0 {
			last, first := candidates[len(candidates)-1].Position, newer[0].Position
			if appitempaging.ComparePosition(last, first) >= 0 {
				return nil, false, appwire.TranscriptItemCursorStale()
			}
		}
		if response.NextCursor != "" {
			boundary := candidates[0].Position
			requestCanonical, err := appitempaging.RebaseCursor(nativeCursor, boundary)
			if err != nil {
				return nil, false, err
			}
			nextCanonical, err := appitempaging.RebaseCursor(response.NextCursor, boundary)
			if err != nil {
				return nil, false, err
			}
			// The request boundary may differ from the returned page boundary;
			// the latter must canonically name the returned page's first item.
			if requestCanonical != nextCanonical || nextCanonical != response.NextCursor {
				return nil, false, appwire.TranscriptItemCursorStale()
			}
		}
		remaining -= len(candidates)
		if remaining <= 0 {
			remaining = appwire.TranscriptItemPageLimit
		}
		pages = append(pages, candidates)
		count += len(candidates)
		nativeCursor = response.NextCursor
	}
	var history []appitempaging.TranscriptItemCandidate
	if count > 0 {
		history = make([]appitempaging.TranscriptItemCandidate, 0, count)
	}
	for i := range slices.Backward(pages) {
		history = append(history, pages[i]...)
	}
	if err := appitempaging.ValidateCandidates(history); err != nil {
		return nil, false, err
	}
	return history, true, ctx.Err()
}

func localDaemonItemSnapshotIdentity(snapshot localDaemonItemSnapshot) appitempaging.CursorIdentity {
	return appitempaging.CursorIdentity{
		ThreadRef:         snapshot.state.ThreadRef,
		Incarnation:       snapshot.state.Incarnation,
		ProjectionVersion: localDaemonItemCursorProjectionVersion,
	}
}

// advanceLocalDaemonItemSnapshot authenticates a bounded-to-complete transition
// before either complete caller can discard its retained native generation.
func (s *LocalDaemonSource) advanceLocalDaemonItemSnapshot(ctx context.Context, resolved localDaemonItemThread, itemsView string, previous itemSnapshotState, candidates []appitempaging.TranscriptItemCandidate, complete bool) (itemSnapshotState, bool, error) {
	next, extends := itemSnapshotStateAdvance(previous, candidates, complete)
	if !extends || !complete || previous.NativeCursor == "" || previous.SourceIdentity != localDaemonItemDaemonIdentity(resolved.entry) {
		return next, extends, nil
	}
	// Rebase at the retained last item: native pages authenticate everything
	// older, while the span digest above authenticates that last item itself.
	boundary := slices.IndexFunc(candidates, func(candidate appitempaging.TranscriptItemCandidate) bool {
		return candidate.Position == previous.LastPosition
	})
	if boundary < 0 {
		return next, false, nil
	}
	cursor, err := appitempaging.RebaseCursor(previous.NativeCursor, previous.LastPosition)
	if err != nil {
		return next, false, err
	}
	// This walk starts at the retained span's last item rather than at the
	// daemon page's own boundary, so it covers the visible page on top of the
	// hidden prefix. Its bound carries the visible page, so any session the
	// prefix walk authenticates also passes here.
	history, complete, err := s.localDaemonHiddenHistory(ctx, resolved, itemsView, cursor, candidates[boundary:], previous.ItemCount, localDaemonHiddenPrefixMaxPages+localDaemonHiddenAdvanceExtraPages)
	if ctx.Err() != nil {
		return next, false, ctx.Err()
	}
	if err != nil {
		if localDaemonItemCursorStale(err) {
			return next, false, nil
		}
		return next, false, err
	}
	if !complete {
		// The retained span sits behind more history than the walk will read.
		// Rotate rather than pay for it on every read.
		return next, false, nil
	}
	return next, itemSnapshotStateMatchesCompleteCandidates(next, history), nil
}

func localDaemonItemCursorStale(err error) bool {
	wire, ok := errors.AsType[appwire.WireError](err)
	if !ok || wire.Code != appwire.CodeInvalidParams {
		return false
	}
	data, _ := appwire.DecodedErrorData(wire.Data)
	return data.EvenerErrorInfo == appwire.ErrorTranscriptItemCursorStale
}

type localDaemonItemThread struct {
	entry     rendezvous.Entry
	threadID  string
	routeRef  string
	pagingRef string
}

func (s *LocalDaemonSource) resolveLocalDaemonItemThread(rawRef, threadID string) (localDaemonItemThread, error) {
	entry, err := s.entryForReadRef(rawRef, threadID)
	if err != nil {
		return localDaemonItemThread{}, err
	}
	threadID = firstLocalNonEmpty(entry.SessionID, entry.ThreadID, threadID)
	routeRef := localDaemonWorkspaceRef(s.sourceID, entry, threadID)
	pagingRef := rawRef
	if parsed, parseErr := appwire.ParseRef(rawRef); parseErr == nil {
		pagingRef = parsed.String()
	}
	if pagingRef == "" {
		pagingRef = routeRef
	}
	return localDaemonItemThread{
		entry:     entry,
		threadID:  threadID,
		routeRef:  routeRef,
		pagingRef: pagingRef,
	}, nil
}

func (s *LocalDaemonSource) refreshLocalDaemonItemSnapshot(
	ctx context.Context,
	resolved localDaemonItemThread,
	itemsView string,
	itemLimit int,
) (localDaemonItemSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return localDaemonItemSnapshot{}, err
	}
	response, err := s.ReadThread(ctx, appwire.ThreadReadParams{
		Ref:          resolved.routeRef,
		ThreadID:     resolved.threadID,
		IncludeTurns: true,
		ItemsView:    itemsView,
		ItemLimit:    itemLimit,
	})
	if err != nil {
		return localDaemonItemSnapshot{}, err
	}
	if err := appwire.ValidateThreadReadItemResponse(response); err != nil {
		return localDaemonItemSnapshot{}, err
	}
	candidates, err := localDaemonItemCandidates(response.Thread.Turns)
	if err != nil {
		return localDaemonItemSnapshot{}, err
	}
	if err := appitempaging.ValidateCandidates(candidates); err != nil {
		return localDaemonItemSnapshot{}, err
	}

	daemonIdentity := localDaemonItemDaemonIdentity(resolved.entry)
	previous, exists := s.itemSnapshots.peek(resolved.pagingRef)
	incarnation := previous.Incarnation
	complete := response.OlderCursor == ""
	// A complete cached snapshot has authenticated its whole prefix, but a later
	// bounded refresh hides that prefix. Reconstruct it across a bounded number
	// of pages; a longer span rotates the snapshot, as a read must not pay one
	// daemon round trip per page of transcript.
	hiddenPrefix := exists && previous.SourceIdentity == daemonIdentity && previous.Prefix && !complete
	if hiddenPrefix {
		candidates, complete, err = s.localDaemonHiddenPrefix(ctx, resolved, itemsView, response.OlderCursor, candidates, previous.ItemCount)
		if err != nil {
			return localDaemonItemSnapshot{}, err
		}
		if !complete {
			previous, exists = itemSnapshotState{}, false
		}
	}
	next, extends, err := s.advanceLocalDaemonItemSnapshot(ctx, resolved, itemsView, previous, candidates, complete)
	if err != nil {
		return localDaemonItemSnapshot{}, err
	}
	if !exists || incarnation == "" || previous.ThreadRef != resolved.pagingRef || previous.SourceIdentity != daemonIdentity || !extends {
		incarnation = fmt.Sprintf("local-daemon-incarnation-%d", localDaemonItemIncarnationSequence.Add(1))
		next = itemSnapshotStateForCandidates(resolved.pagingRef, incarnation, daemonIdentity, candidates, complete)
	}
	next.ThreadRef = resolved.pagingRef
	next.Incarnation = incarnation
	next.SourceIdentity = daemonIdentity
	next.NativeCursor = response.OlderCursor
	if err := ctx.Err(); err != nil {
		return localDaemonItemSnapshot{}, err
	}
	current := localDaemonItemSnapshot{
		Candidates: candidates,
		state:      next,
		history:    ReadHistoryIdentity(response),
	}
	return current, nil
}

func localDaemonItemCandidates(turns []appwire.Turn) ([]appitempaging.TranscriptItemCandidate, error) {
	candidates, err := appitempaging.CandidatesFromTurns(turns)
	if err != nil {
		return nil, err
	}
	for index := range candidates {
		if candidates[index].Item.TurnID == "" {
			candidates[index].Item.TurnID = candidates[index].TurnID
		}
	}
	return candidates, nil
}

// localDaemonInitialItemCandidates preserves positions supplied by the daemon
// and rejects every unpositioned item in the item-only read response.
func localDaemonInitialItemCandidates(response appwire.ThreadReadResponse) ([]appitempaging.TranscriptItemCandidate, error) {
	return localDaemonItemCandidates(response.Thread.Turns)
}

// ThreadMetadataReadSource is optionally implemented by federated sources that
// can forward evener/thread/metadata/read directly to a peer hub so the peer
// takes its own non-relaying snapshot path (falling back to non-subscribing
// thread/read on older peers).
type ThreadMetadataReadSource interface {
	ReadThreadMetadata(ctx context.Context, ref string) (appwire.ThreadReadResponse, error)
}

// RelaySessionSource is implemented by the retained local-daemon source, which
// preserves one ordered upstream snapshot-to-live stream.
type RelaySessionSource interface {
	ResolveRelaySession(appwire.ThreadReadParams) (appwire.Ref, error)
	AcquireRelaySession(appwire.Ref) (RelaySessionRoutePublicationLease, error)
}

type RelaySessionLease interface {
	Read(context.Context, appwire.ThreadReadParams) (RelayReadResult, error)
	Listen(context.Context) (<-chan RelayDelivery, error)
	Close()
}

// RelaySessionRoutePublicationLease lets the hub publish the response's
// authoritative routing identity before the session waits for pre-cut delivery
// acknowledgements. The ordinary Read method remains available to callers that
// do not own a routing index.
type RelaySessionRoutePublicationLease interface {
	RelaySessionLease
	ReadWithRoutePublication(context.Context, appwire.ThreadReadParams, *RelayRoutePublication) (RelayReadResult, error)
}

// RelayRoutePublication brackets route discovery inside the source's serialized
// read. Begin runs after command admission and before the upstream request, so a
// queued read cannot hold up delivery acknowledgements owed by an earlier read.
// Publish installs authoritative routes before the pre-response barrier drains.
// The caller releases its ownership when Read fails or its handoff finishes.
type RelayRoutePublication struct {
	Begin   func()
	Publish func(context.Context, appwire.Thread) error
}

type RelayReadResult struct {
	Response appwire.ThreadReadResponse
	Handoff  RelayHandoff
}

type RelayHandoff interface {
	Prepare() bool
	Commit() bool
	Abort() bool
}

type RelayDelivery struct {
	Notification appwire.Notification
	// DaemonGone marks the relay's own announcement that the daemon behind
	// this session is gone (DaemonGoneResync), the one notification the hub
	// fans out to every route it serves. Nothing a daemon sends carries it.
	DaemonGone bool
	// Acknowledge reports that the hub consumed the delivery. The hub calls
	// it at most once per delivery.
	Acknowledge func()
	// Proceed transfers bounded pending ownership to the listener without
	// acknowledging the delivery. It permits later ordered publications to
	// reach that listener; capture barriers still wait for Acknowledge.
	Proceed func()
}
