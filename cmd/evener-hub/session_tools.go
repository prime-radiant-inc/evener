package hub

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appitempaging"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/transcriptindex"
)

type sessionOperations struct {
	cfg     hubcore.WebConfig
	sources *appsource.Registry
	// hubID is this hub's durable nonsecret identity, from the identity
	// store. It names the hub in session-tools bindings and the bridge
	// identify exchange; it carries no authority.
	hubID        string
	navigation   *NavigationService
	sharedRoster *attentionBroker
	roster       attentionBroker // fallback for standalone AppRPC servers without a shared broker
	resolve      topLevelSessionResolver
	relays       *hubRelay
	server       *appserver.Server
	schedules    *hubSchedules
	// messageRates limits how fast each session messages others.
	messageRates sessionMessageRates
	controllers  controllerHubs

	canonicalItemsOnce sync.Once
	canonicalItems     *transcriptCanonicalStore

	peerIdentityOnce sync.Once
	peerPub          string
	peerPriv         ed25519.PrivateKey
}

func (o *sessionOperations) canonicalItemStore() *transcriptCanonicalStore {
	o.canonicalItemsOnce.Do(func() {
		o.canonicalItems = newTranscriptCanonicalStore(transcriptCanonicalStoreMaxBytes)
	})
	return o.canonicalItems
}

func (o *sessionOperations) canonicalWindowOptions(
	source appsource.Source,
	base appwire.Thread,
	result transcriptItemCandidateResult,
	params appwire.ThreadWindowParams,
	itemLimit int,
	appliedBy string,
	origin appitempaging.FetchCursorOrigin,
	journal string,
) transcriptWindowPackOptions {
	options := transcriptWindowOptionsFor(result, params, itemLimit, appliedBy, origin)
	options.JournalTarget = journal
	options.CanonicalizeCandidates = func(candidates []appitempaging.TranscriptItemCandidate) ([]appitempaging.TranscriptItemCandidate, error) {
		return canonicalizeTranscriptItemCandidates(source, base, candidates)
	}
	o.retainCanonicalWindowOptions(&options)
	return options
}

// transcriptWindowOrigin maps a read's source and compatibility mode to the
// recorded appliedBy label and the fetch-cursor origin its retained entries
// belong to.
func transcriptWindowOrigin(source appsource.Source, hubCompatibility bool) (string, appitempaging.FetchCursorOrigin) {
	if hubCompatibility {
		return transcriptWindowAppliedByHubCompat, appitempaging.FetchCursorOriginHubCompat
	}
	fetchOrigin := appitempaging.FetchCursorOriginServingDaemon
	if _, remote := source.(*appsource.RemoteHubSource); remote {
		fetchOrigin = appitempaging.FetchCursorOriginRemoteSource
	}
	return transcriptWindowAppliedByServingDaemon, fetchOrigin
}

func (o *sessionOperations) retainCanonicalWindowOptions(options *transcriptWindowPackOptions) {
	store := o.canonicalItemStore()
	canonicalize := options.CanonicalizeCandidates
	type itemKey struct {
		position appwire.ThreadItemPosition
		version  uint64
		// token identifies the retained entry the cursor was minted for. An
		// eviction during budget trimming gives the retried item a new token,
		// and a memo keyed without it would hand back the retired one.
		token string
	}
	encodedCursors := make(map[itemKey]string)
	mintFetchCursor := options.MintFetchCursor
	options.MintFetchCursor = func(candidate appitempaging.TranscriptItemCandidate, token string) (string, error) {
		key := itemKey{position: candidate.Position, version: candidate.Item.Version, token: token}
		if cursor := encodedCursors[key]; cursor != "" {
			return cursor, nil
		}
		cursor, err := mintFetchCursor(candidate, token)
		if err == nil {
			encodedCursors[key] = cursor
		}
		return cursor, err
	}
	options.CanonicalizeCandidates = func(candidates []appitempaging.TranscriptItemCandidate) ([]appitempaging.TranscriptItemCandidate, error) {
		canonical := candidates
		var err error
		if canonicalize != nil {
			canonical, err = canonicalize(candidates)
		}
		if err != nil {
			return nil, err
		}
		for index := range canonical {
			if canonical[index].Item.Version == 0 {
				continue
			}
			if options.fetchTokens == nil {
				continue
			}
			token, ok := store.retainedToken(fetchEntryTriple(options.fetchTokens.identity, canonical[index]))
			if !ok {
				continue
			}
			retained, ok := store.borrow(token)
			if !ok {
				continue
			}
			if err := json.Unmarshal(retained, &canonical[index].Item); err != nil {
				return nil, err
			}
		}
		return canonical, nil
	}
	options.RetainFetchItem = func(token string, candidate appitempaging.TranscriptItemCandidate) error {
		if options.fetchTokens == nil {
			return nil
		}
		return store.putItem(token, fetchEntryTriple(options.fetchTokens.identity, candidate), candidate.Item, options.JournalTarget)
	}
	options.RetainCanonicalItem = func(candidate appitempaging.TranscriptItemCandidate) (appitempaging.TranscriptItemCandidate, error) {
		if options.fetchTokens == nil || candidate.Item.Version == 0 {
			return candidate, nil
		}
		item, err := store.retainOrReuseItem(fetchEntryTriple(options.fetchTokens.identity, candidate), candidate.Item)
		if err != nil {
			return candidate, err
		}
		candidate.Item = item
		return candidate, nil
	}
	if options.fetchTokens != nil {
		options.fetchTokens.assign = func(identity appitempaging.CursorIdentity, candidate appitempaging.TranscriptItemCandidate) (string, error) {
			return store.tokenFor(fetchEntryTriple(identity, candidate)), nil
		}
	}
}

// retainRemoteWindowItems retains the owning hub's encoding of each item a
// forwarded window truncated, re-minting its fetch cursor against this hub's
// store. namedThread is the threadId the request itself named; the fetch names
// it to the owning hub, and none keeps the fetch ref-only so that hub resolves
// its own stable ref.
func (o *sessionOperations) retainRemoteWindowItems(
	ctx context.Context,
	remote *appsource.RemoteHubSource,
	ref string,
	namedThread string,
	window appwire.Thread,
) error {
	hasFetchCursor := false
	for _, turn := range window.Turns {
		for _, item := range turn.Items {
			hasFetchCursor = hasFetchCursor || item.FetchCursor != ""
		}
	}
	if !hasFetchCursor {
		return nil
	}
	store := o.canonicalItemStore()
	// The owning hub's retained encoding of the item behind each returned token
	// is what the window showed. Resolving it from the token keeps file-backed
	// descriptors stable even when they changed, without an item-version change,
	// between the window and this retention. An owner that cannot resolve the
	// token — an older hub, or one that already retired the entry — leaves the
	// item without a controller entry: its fetch fails typed stale rather than
	// serving a freshly enriched encoding the cursor never named.
	for turnIndex := range window.Turns {
		items := window.Turns[turnIndex].Items
		for itemIndex := range items {
			visible := &items[itemIndex]
			if visible.FetchCursor == "" {
				continue
			}
			cursor, identity, err := appitempaging.DecodeFetchCursorForRef(visible.FetchCursor, ref)
			if err != nil {
				return err
			}
			item, resolved, err := remote.FetchRetainedItem(ctx, ref, identity, cursor)
			if err != nil {
				if retainedFetchUnavailable(err) {
					continue
				}
				return err
			}
			if !resolved {
				continue
			}
			item = translateRetainedRemoteItem(remote, item)
			triple := remoteCanonicalTriple(identity, cursor.Token)
			key := store.tokenFor(triple)
			// The owning hub's token is stable across re-retentions, so it cannot
			// tell this retained encoding from one enriched after an eviction.
			// The cursor carries the controller's own token instead, and the
			// fetch forwards the recorded remote token for the remote hop.
			store.retainRemoteToken(key, cursor.Token)
			if err := store.putItem(key, triple, item, namedThread); err != nil {
				return err
			}
			cursor.Token = key
			visible.FetchCursor, err = appitempaging.EncodeFetchCursor(identity, cursor)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// translateRetainedRemoteItem applies the item-level translation the window's
// own items received: the remote source moves refs and image routes into the
// controller namespace, and this hub neutralizes any image route still relative
// to the owning hub. The result is the encoding the window showed, complete.
func translateRetainedRemoteItem(remote *appsource.RemoteHubSource, item appwire.ThreadItem) appwire.ThreadItem {
	item = remote.TranslateItem(item)
	thread := enrichSourcedThreadImages(remote, appwire.Thread{Turns: []appwire.Turn{{Items: []appwire.ThreadItem{item}}}})
	return thread.Turns[0].Items[0]
}

// retainedFetchUnavailable reports whether the owning hub refused to resolve
// the token itself: an owner that predates token resolution answers stale, and
// one that retired the entry says so typed. The item keeps its displayed form
// and no controller entry; its fetch is typed stale rather than resolving to a
// different encoding.
func retainedFetchUnavailable(err error) bool {
	var wire appwire.WireError
	if !errors.As(err, &wire) {
		return false
	}
	data, ok := appwire.DecodedErrorData(wire.Data)
	if !ok {
		return false
	}
	return data.EvenerErrorInfo == appwire.ErrorTranscriptItemCursorStale ||
		data.EvenerErrorInfo == appwire.ErrorFetchUnavailableRemote
}

// remoteCanonicalTriple names the controller-owned retention entry for a
// remote hub's fetch token. The remote mints that token for its own encoding,
// and the controller retains the enriched copy it measured under a token of
// its own, so an eviction or restart retires the cursor instead of reviving it
// against bytes enriched from a newer source item.
func remoteCanonicalTriple(identity appitempaging.CursorIdentity, token string) string {
	return "remote\x00" + identity.ThreadRef + "\x00" + identity.Incarnation + "\x00" + token
}

type boundSessionOperations struct {
	owner   *sessionOperations
	local   *appsource.LocalDaemonSource
	binding appwire.SessionBinding
}

type sessionBindingContextKey struct{}

func sessionInputProof(ctx context.Context, caller appwire.ManagerView) (*appwire.SessionActorProof, error) {
	binding, ok := ctx.Value(sessionBindingContextKey{}).(appwire.SessionBinding)
	if !ok || binding.BindingID == "" || binding.Ref != caller.Ref {
		return nil, appwire.InvalidRequest("authenticated session binding is required")
	}
	// The target source fills BindingID from the connection it actually uses.
	// This binding only authenticates the caller at the hub boundary.
	return &appwire.SessionActorProof{CallerRef: caller.Ref, Actor: appwire.SessionActor{Kind: "manager", ProjectManager: caller.ProjectManager}}, nil
}

func (o *sessionOperations) install() {
	if o.hubID == "" {
		return
	}
	o.sources.SetOnSessionToolsAdd(o.installSource)
	for _, source := range o.sources.All() {
		o.installSource(source)
	}
}

func (o *sessionOperations) installSource(source appsource.Source) {
	if local, ok := source.(*appsource.LocalDaemonSource); ok {
		local.SetSessionTools(func(binding appwire.SessionBinding) (appwire.SessionHubClient, error) {
			// Ordinary workers need a binding to authenticate incoming Manager
			// input. Outbound operations still check the caller's Manager bit.
			_, err := local.SessionToolsThread(binding)
			if err != nil {
				return nil, err
			}
			binding.HubID = o.hubID
			return &boundSessionOperations{owner: o, local: local, binding: binding}, nil
		}, func() (string, error) { return o.hubID, nil })
	}
}

func (o *sessionOperations) registerRemoteInput() {
	appserver.HandleTyped(o.server.Router(), appwire.MethodHubSessionToolsInput, func(ctx context.Context, input appwire.SessionToolsInput) (any, error) {
		if hostRoutingOrigin(ctx) != hostRoutingOriginBridge {
			return nil, appwire.InvalidRequest("identified hub bridge required")
		}
		peer := appserver.SessionToolsPeerID(ctx)
		if peer == "" || peer == "local" || !appwire.ValidRefPart(peer) {
			return nil, appwire.InvalidRequest("identified hub bridge required")
		}
		caller, err := appwire.ParseRef(input.CallerRef)
		if err != nil || caller.SourceID != "local" {
			return nil, appwire.InvalidParams("bridge caller must be a local Manager ref")
		}
		// The authenticated peer admits its own Manager. Qualify that caller so
		// the target's saved actor cannot be mistaken for a session on this hub.
		caller.SourceID = peer
		proof := &appwire.SessionActorProof{CallerRef: caller.String(), Actor: appwire.SessionActor{Kind: "manager", ProjectManager: input.ProjectManager}}
		decode := func(out any) error {
			decoder := json.NewDecoder(bytes.NewReader(input.Params))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(out); err != nil {
				return appwire.InvalidParams(err.Error())
			}
			return nil
		}
		switch input.Method {
		case appwire.MethodTurnStart:
			var p appwire.TurnStartParams
			if err := decode(&p); err != nil {
				return nil, err
			}
			if p.ManagerProof != nil {
				return nil, appwire.InvalidParams("actor metadata is not a bridge argument")
			}
			p.ManagerProof = proof
			return o.Start(ctx, p)
		case appwire.MethodTurnQueue:
			var p appwire.TurnQueueParams
			if err := decode(&p); err != nil {
				return nil, err
			}
			if p.ManagerProof != nil {
				return nil, appwire.InvalidParams("actor metadata is not a bridge argument")
			}
			p.ManagerProof = proof
			return o.Queue(ctx, p)
		case appwire.MethodTurnSteer:
			var p appwire.TurnSteerParams
			if err := decode(&p); err != nil {
				return nil, err
			}
			if p.ManagerProof != nil {
				return nil, appwire.InvalidParams("actor metadata is not a bridge argument")
			}
			p.ManagerProof = proof
			return o.Steer(ctx, p)
		case appwire.MethodTurnDrainAsSteer:
			var p appwire.TurnDrainAsSteerParams
			if err := decode(&p); err != nil {
				return nil, err
			}
			if p.ManagerProof != nil {
				return nil, appwire.InvalidParams("actor metadata is not a bridge argument")
			}
			p.ManagerProof = proof
			return drainQueueControl(ctx, o.cfg, o.sources, p)
		case appwire.MethodTurnPromoteQueuedAsSteer:
			var p appwire.TurnPromoteQueuedAsSteerParams
			if err := decode(&p); err != nil {
				return nil, err
			}
			if p.ManagerProof != nil {
				return nil, appwire.InvalidParams("actor metadata is not a bridge argument")
			}
			p.ManagerProof = proof
			return promoteQueuedControl(ctx, o.cfg, o.sources, p)
		case appwire.MethodEvenerSandboxEscalationResolve:
			var p appwire.SandboxEscalationResolveParams
			if err := decode(&p); err != nil {
				return nil, err
			}
			if p.ManagerProof != nil {
				return nil, appwire.InvalidParams("actor metadata is not a bridge argument")
			}
			p.ManagerProof = proof
			return o.resolveApproval(ctx, p)
		default:
			return nil, appwire.MethodNotFound(input.Method)
		}
	})
}

func reconcileSessionTools(sources *appsource.Registry) {
	for _, source := range sources.All() {
		if local, ok := source.(*appsource.LocalDaemonSource); ok {
			local.ReconcileSessionTools()
		}
	}
}

func startSessionTools(ctx context.Context, sources *appsource.Registry, start func(func())) {
	for _, source := range sources.All() {
		if local, ok := source.(*appsource.LocalDaemonSource); ok {
			start(func() { local.RunSessionTools(ctx) })
		}
	}
}

func (b *boundSessionOperations) State(ctx context.Context) (appwire.ManagerView, error) {
	var view appwire.ManagerView
	if err := ctx.Err(); err != nil {
		return view, err
	}
	return b.localCaller()
}

func (b *boundSessionOperations) localCaller() (appwire.ManagerView, error) {
	thread, err := b.local.SessionToolsThread(b.binding)
	if err != nil {
		return appwire.ManagerView{}, err
	}
	return appwire.ManagerView{
		Ref: thread.Evener.Ref, InstanceID: thread.Evener.InstanceID,
		Manager: thread.Evener.Manager, ProjectManager: thread.Evener.ProjectManager,
	}, nil
}

func (b *boundSessionOperations) Invoke(ctx context.Context, request appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	view, err := b.State(ctx)
	if err != nil {
		return appwire.SessionOperationResponse{}, err
	}
	ctx = context.WithValue(ctx, sessionBindingContextKey{}, b.binding)
	return b.owner.Invoke(ctx, view, request)
}

func transcriptReadFollowUps(params appwire.ThreadTurnsListParams, page appwire.ThreadTurnsListResponse) []appwire.SessionStatusFollowUp {
	followUps := make([]appwire.SessionStatusFollowUp, 0)
	seen := make(map[string]struct{})
	appendCursor := func(cursor string) {
		if cursor == "" {
			return
		}
		if _, ok := seen[cursor]; ok {
			return
		}
		seen[cursor] = struct{}{}
		followUps = append(followUps, appwire.SessionStatusFollowUp{
			Tool: "read_transcript",
			Arguments: appwire.SessionStatusArguments{Hub: appwire.SessionStatusTarget{
				ThreadWindowParams: params.ThreadWindowParams,
				Ref:                params.Ref, Cursor: cursor, ItemLimit: params.ItemLimit,
			}},
		})
	}
	if page.Window != nil {
		appendCursor(page.Window.ContinuationCursor)
	}
	for _, turn := range page.Data {
		if turn.Elision != nil {
			appendCursor(turn.Elision.ContinuationCursor)
		}
	}
	appendCursor(page.NextCursor)
	return followUps
}

func (o *sessionOperations) Invoke(ctx context.Context, caller appwire.ManagerView, request appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	var response appwire.SessionOperationResponse
	var err error
	request, err = appwire.NormalizeSessionOperationRequest(request)
	if err != nil {
		return response, err
	}
	if err := request.Validate(); err != nil {
		return response, err
	}
	if request.Peers != nil {
		peers, err := o.peers(ctx, caller, *request.Peers)
		if err != nil {
			return response, err
		}
		response.Actor = appwire.SessionActor{Kind: "peer"}
		response.Peers = &peers
		return response, nil
	}
	if request.Message != nil {
		message, err := o.message(ctx, caller, *request.Message)
		if err != nil {
			return response, err
		}
		response.Actor = appwire.SessionActor{Kind: "peer"}
		response.Message = &message
		return response, nil
	}
	if request.Projects != nil {
		// Only another hub on this hub's bridge is answered a roster.
		return response, appwire.InvalidRequest("a project roster is answered over an identified hub bridge")
	}
	if request.Spawn != nil {
		created, err := o.spawnSession(ctx, caller, *request.Spawn)
		if err != nil {
			return response, err
		}
		response.Actor = appwire.SessionActor{Kind: "peer"}
		response.Create = &created
		return response, nil
	}
	// The authenticated connection resolves the caller and its start-time
	// Manager property from the daemon, never from tool arguments.
	if !caller.Manager {
		return response, appwire.InvalidRequest("session is not a Manager")
	}
	ctx = appsource.WithManagerInputCaller(ctx, caller)
	response.Actor = appwire.SessionActor{Kind: "manager", ManagerRef: caller.Ref, ProjectManager: caller.ProjectManager}
	var proof *appwire.SessionActorProof
	if request.Start != nil || request.Queue != nil || request.Steer != nil || request.Control != nil {
		proof, err = sessionInputProof(ctx, caller)
		if err != nil {
			return response, err
		}
	}
	if request.WatchTargets != nil {
		check, err := o.managerTargetFilter(ctx, caller)
		if err != nil {
			return response, err
		}
		for _, ref := range request.WatchTargets {
			allowed, err := check(ref)
			// Single watches retire on deletion and pause on uncertainty.
			// A roster can still deliver its confirmed entries.
			if err != nil && len(request.WatchTargets) == 1 {
				if o.ownerConfirmsDeletion(ctx, ref) {
					return response, targetDeletedError(ref, "")
				}
				return response, err
			}
			if allowed {
				response.WatchTargets = append(response.WatchTargets, ref)
			}
		}
		return response, nil
	}
	// Discovery filters its own rows and the scheduler checks both definitions
	// and actual work targets. Model listings have no session target.
	if caller.ProjectManager && request.Discover == nil && request.Schedule == nil && request.Models == nil {
		allowed, err := o.projectOperationTargets(ctx, caller, request)
		if err != nil {
			return response, err
		}
		ctx = context.WithValue(ctx, projectTargetsKey{}, allowed)
	}
	if request.Discover != nil {
		discovery, err := o.discover(ctx, caller, *request.Discover)
		if err != nil {
			return response, err
		}
		response.Discover = &discovery
		for _, thread := range discovery.Threads.Data {
			response.FollowUps = append(response.FollowUps, statusFollowUp(thread.Evener.Ref))
		}
		if request.Discover.Limit <= 0 {
			if err := fitDiscoveryResponse(&response); err != nil {
				return response, err
			}
		}
	} else if request.Read != nil {
		read, err := o.read(appwire.WithHistoryServingFacts(ctx), *request.Read, false)
		if err != nil {
			return response, err
		}
		versioned := appwire.HistoryReadResponse(read)
		response.Read = &versioned
		response.FollowUps = []appwire.SessionStatusFollowUp{statusFollowUp(read.Thread.Evener.Ref)}
	} else if request.Turns != nil {
		page, err := o.turns(appwire.WithHistoryServingFacts(ctx), *request.Turns)
		if err != nil {
			return response, err
		}
		versioned := appwire.HistoryTurnsResponse(page)
		response.Turns = &versioned
		response.FollowUps = transcriptReadFollowUps(*request.Turns, page)
	} else if request.Fetch != nil {
		fetch, err := o.fetch(ctx, *request.Fetch)
		if err != nil {
			return response, err
		}
		response.Fetch = &fetch
		if fetch.FetchCursor != "" {
			response.FollowUps = []appwire.SessionStatusFollowUp{{Tool: "read_transcript", Arguments: appwire.SessionStatusArguments{Hub: appwire.SessionStatusTarget{Ref: request.Fetch.Ref, FetchCursor: fetch.FetchCursor}}}}
		}
	} else if request.Activity != nil {
		page, err := o.activity(ctx, *request.Activity)
		if err != nil {
			return response, err
		}
		response.Activity = &page
		cursor := ""
		if page.Delegates != nil {
			cursor = page.Delegates.Page.NextCursor
		} else if page.Jobs != nil {
			cursor = page.Jobs.Page.NextCursor
		} else if page.Watches != nil {
			cursor = page.Watches.Page.NextCursor
		}
		if cursor != "" {
			response.FollowUps = []appwire.SessionStatusFollowUp{{Tool: "job_list", Arguments: appwire.SessionStatusArguments{Hub: appwire.SessionStatusTarget{Mode: "activity", Ref: request.Activity.Ref, Resource: request.Activity.Resource, Scope: request.Activity.Scope, Cursor: cursor, Limit: request.Activity.Limit}}}}
		}
	} else if request.Tasks != nil {
		page, err := o.tasks(ctx, *request.Tasks)
		if err != nil {
			return response, err
		}
		response.Tasks = &page
		if page.NextOffset != nil {
			response.FollowUps = []appwire.SessionStatusFollowUp{{Tool: "job_list", Arguments: appwire.SessionStatusArguments{Hub: appwire.SessionStatusTarget{Mode: "tasks", Ref: request.Tasks.Ref, Offset: *page.NextOffset, Limit: request.Tasks.Limit, Snapshot: page.Snapshot}}}}
		}
	} else if request.Job != nil {
		job, err := o.managerJob(ctx, *request.Job)
		if err != nil {
			return response, err
		}
		response.Job = &job
		response.FollowUps = []appwire.SessionStatusFollowUp{{Tool: "read_transcript", Arguments: appwire.SessionStatusArguments{Hub: appwire.SessionStatusTarget{Ref: request.Job.Ref, JobID: request.Job.JobID}}}}
	} else if request.JobOutput != nil {
		if caller.ProjectManager {
			if _, err := o.managerJob(ctx, appwire.JobsGetParams{Ref: request.JobOutput.Ref, JobID: request.JobOutput.JobID}); err != nil {
				return response, err
			}
		}
		output, err := hubJobsOutput(ctx, o.cfg, o.sources, *request.JobOutput)
		if err != nil {
			return response, err
		}
		if output.Data.OffsetBytes < output.Data.RetainedStartBytes {
			return response, appwire.SessionUnavailable("job output page precedes retained start")
		}
		response.JobOutput = &output
		if output.Data.OffsetBytes > output.Data.RetainedStartBytes {
			before := output.Data.OffsetBytes
			response.FollowUps = []appwire.SessionStatusFollowUp{{Tool: "read_transcript", Arguments: appwire.SessionStatusArguments{Hub: appwire.SessionStatusTarget{Ref: request.JobOutput.Ref, JobID: request.JobOutput.JobID, BeforeBytes: &before, MaxBytes: request.JobOutput.MaxBytes}}}}
		}
	} else if request.Models != nil {
		models, err := hubModelList(ctx, o.cfg, o.sources, *request.Models)
		if err != nil {
			return response, err
		}
		response.Models = &models
	} else if request.Create != nil {
		created, err := hubThreadStart(ctx, o.cfg, o.sources, *request.Create)
		if err != nil {
			return response, err
		}
		response.Create = &created
	} else if request.Start != nil {
		params := *request.Start
		params.ManagerProof = proof
		start, err := o.Start(ctx, params)
		if err != nil {
			return response, err
		}
		response.Start = &start
	} else if request.Queue != nil {
		params := *request.Queue
		params.ManagerProof = proof
		queue, err := o.Queue(ctx, params)
		if err != nil {
			return response, err
		}
		response.Queue = &queue
	} else if request.Steer != nil {
		params := *request.Steer
		params.ManagerProof = proof
		steer, err := o.Steer(ctx, params)
		if err != nil {
			return response, err
		}
		response.Steer = &steer
	} else if request.Control != nil {
		params := *request.Control
		if params.Approval != nil {
			approval := *params.Approval
			approval.ManagerProof = proof
			params.Approval = &approval
		}
		if params.DrainQueue != nil {
			if params.DrainQueue.ManagerProof != nil {
				return response, appwire.InvalidParams("actor metadata is not a control argument")
			}
			drain := *params.DrainQueue
			drain.ManagerProof = proof
			params.DrainQueue = &drain
		}
		if params.PromoteQueued != nil {
			if params.PromoteQueued.ManagerProof != nil {
				return response, appwire.InvalidParams("actor metadata is not a control argument")
			}
			promote := *params.PromoteQueued
			promote.ManagerProof = proof
			params.PromoteQueued = &promote
		}
		control, err := o.Control(ctx, params)
		if err != nil {
			return response, err
		}
		control.Actor = response.Actor
		if control.Clear != nil {
			control.Clear.Receipt.Actor = response.Actor
		}
		if control.DrainQueue != nil {
			control.DrainQueue.Receipt.Actor = response.Actor
		}
		if control.PromoteQueued != nil {
			control.PromoteQueued.Receipt.Actor = response.Actor
		}
		if control.CancelQueued != nil {
			control.CancelQueued.Receipt.Actor = response.Actor
		}
		if control.HumanNotes != nil {
			control.HumanNotes.Receipt.Actor = response.Actor
		}
		response.Control = &control
	} else if request.Stop != nil {
		stop, err := o.Stop(ctx, *request.Stop)
		if err != nil {
			return response, err
		}
		stop.Actor = response.Actor
		if stop.Interrupt != nil {
			stop.Interrupt.Receipt.Actor = response.Actor
		}
		response.Stop = &stop
	} else if request.Schedule != nil {
		sched, err := handleScheduleArm(appsource.WithManagerInputCaller(ctx, appwire.ManagerView{}), o.schedules, caller, *request.Schedule)
		if err != nil {
			return response, err
		}
		response.Schedule = &sched
	}
	if request.Discover != nil || request.Read != nil || request.Turns != nil || request.Fetch != nil || request.Activity != nil || request.Tasks != nil || request.Job != nil || request.JobOutput != nil || request.Models != nil {
		// A per-item stamp bound cannot enforce a per-response cap, and the
		// response assembled above can carry an oversized call list on any of
		// the Manager read paths (initial read, continuation, saved session).
		// Rebuild it once with the call lists off so the Manager gets a page
		// rather than a refusal; the wider node read keeps the full stamp.
		fitted, fitErr := managerReadFitUnderCap(response)
		if fitErr != nil {
			return appwire.SessionOperationResponse{}, fitErr
		}
		response = fitted
	}
	return response, nil
}

func (o *sessionOperations) fetch(ctx context.Context, request appwire.SessionFetchRequest) (appwire.SessionFetchResponse, error) {
	cursor, identity, err := appitempaging.DecodeFetchCursorForRef(request.FetchCursor, request.Ref)
	if err != nil {
		return appwire.SessionFetchResponse{}, err
	}
	requestedCursor := cursor
	cursor.Offset = 0
	if cursor.Origin == appitempaging.FetchCursorOriginRemoteSource {
		// Forward the owning hub's token when the controller still holds the
		// entry it was recorded with. Without one the remote hop still runs and
		// answers its own typed error; the local borrow below then reports the
		// controller's loss as stale rather than preempting that answer.
		if remoteToken, ok := o.canonicalItemStore().remoteToken(cursor.Token); ok {
			cursor.Token = remoteToken
		}
	}
	validationCursor, err := appitempaging.EncodeFetchCursor(identity, cursor)
	if err != nil {
		return appwire.SessionFetchResponse{}, err
	}
	journal, journalKnown := o.canonicalItemStore().journalTarget(requestedCursor.Token)
	if allowed := projectTargets(ctx); allowed != nil && journal != "" && !allowed(managerOwnerRef(request.Ref, localAppRef(journal))) {
		return appwire.SessionFetchResponse{}, appwire.InvalidRequest("transcript owner is not confirmed in this project")
	}
	switch cursor.Origin {
	case appitempaging.FetchCursorOriginServingDaemon:
		read, err := o.read(ctx, appwire.ThreadReadParams{Ref: request.Ref, FetchCursor: validationCursor}, false)
		if err != nil {
			return appwire.SessionFetchResponse{}, err
		}
		if read.Fetch == nil {
			return appwire.SessionFetchResponse{}, appwire.TranscriptItemCursorStale()
		}
	case appitempaging.FetchCursorOriginRemoteSource:
		source, err := sourceForThreadWithDeletionFence(ctx, o.cfg, o.sources, request.Ref, "")
		if err != nil {
			return appwire.SessionFetchResponse{}, err
		}
		remote, ok := source.(*appsource.RemoteHubSource)
		if !ok {
			return appwire.SessionFetchResponse{}, appwire.TranscriptItemCursorStale()
		}
		if _, err := remote.FetchTranscriptItem(ctx, request.Ref, journal, identity, cursor); err != nil {
			return appwire.SessionFetchResponse{}, err
		}
	case appitempaging.FetchCursorOriginSavedIndex:
		if _, err := fetchSavedTranscriptItem(ctx, o.cfg, request.Ref, journal, identity, cursor); err != nil {
			return appwire.SessionFetchResponse{}, err
		}
	case appitempaging.FetchCursorOriginHubCompat:
		if !journalKnown {
			return appwire.SessionFetchResponse{}, appwire.TranscriptItemCursorStale()
		}
		if _, err := o.fetchHubCompatibilityTranscriptItem(ctx, request.Ref, journal, identity, cursor); err != nil {
			return appwire.SessionFetchResponse{}, err
		}
	default:
		return appwire.SessionFetchResponse{}, appwire.TranscriptItemCursorStale()
	}
	canonical, ok := o.canonicalItemStore().borrow(requestedCursor.Token)
	if !ok {
		return appwire.SessionFetchResponse{}, appwire.TranscriptItemCursorStale()
	}
	return appitempaging.BuildFetchResponseBytes(canonical, identity, requestedCursor)
}

func (o *sessionOperations) fetchHubCompatibilityTranscriptItem(
	ctx context.Context,
	ref string,
	journal string,
	identity appitempaging.CursorIdentity,
	cursor appitempaging.FetchCursor,
) (appwire.SessionFetchResponse, error) {
	source, err := sourceForThreadWithDeletionFence(ctx, o.cfg, o.sources, ref, "")
	if err != nil {
		return appwire.SessionFetchResponse{}, err
	}
	legacy, ok := source.(appsource.LegacyPageCandidateSource)
	if !ok {
		return appwire.SessionFetchResponse{}, appwire.ItemUnreachableOnCompat()
	}
	params := appwire.ThreadReadParams{
		Ref: ref, ThreadID: journal, IncludeTurns: true, ItemsView: string(appwire.TurnItemsViewFragment), ItemLimit: appwire.TranscriptItemPageLimit,
	}
	read, err := source.ReadThread(ctx, params)
	if err != nil {
		return appwire.SessionFetchResponse{}, err
	}
	result, err := legacy.ItemCandidatesFromLegacyPage(ctx, params, read)
	if err != nil {
		return appwire.SessionFetchResponse{}, err
	}
	sourceIncarnation, ok := appwire.ThreadWindowSourceIncarnation(identity.Incarnation)
	if !ok || result.Identity.ThreadRef != identity.ThreadRef || result.Identity.Incarnation != sourceIncarnation {
		return appwire.SessionFetchResponse{}, appwire.TranscriptItemCursorStale()
	}
	for _, candidate := range result.Candidates.Candidates {
		if candidate.Position == cursor.Position {
			return appitempaging.BuildFetchResponse(candidate.Item, identity, cursor)
		}
	}
	if result.Exhausted || !sourceAdvertisesPageBefore(source, ref) {
		return appwire.SessionFetchResponse{}, appwire.ItemUnreachableOnCompat()
	}
	candidates := result.Candidates.Candidates
	for range hubCompatFetchPageLimit {
		if len(candidates) == 0 || appitempaging.ComparePosition(candidates[0].Position, cursor.Position) <= 0 {
			return appwire.SessionFetchResponse{}, appwire.ItemUnreachableOnCompat()
		}
		before := candidates[0].Position
		page, err := source.ListTurns(ctx, appwire.ThreadTurnsListParams{
			Ref: ref, ThreadID: journal, Before: &before, ItemsView: string(appwire.TurnItemsViewFragment), ItemLimit: appwire.TranscriptItemPageLimit,
		})
		if err != nil {
			return appwire.SessionFetchResponse{}, err
		}
		if err := appwire.ValidateThreadTurnsListItemResponse(page); err != nil {
			return appwire.SessionFetchResponse{}, err
		}
		// The initial read's incarnation was checked above. A Clear or rewrite
		// between pages can reuse a position and version in a new incarnation,
		// so every recovery page must still come from the history the cursor
		// was minted against before its candidates are trusted.
		if !compatRecoveryHistoryMatches(result.History, appsource.PageHistoryIdentity(page)) {
			return appwire.SessionFetchResponse{}, appwire.TranscriptItemCursorStale()
		}
		candidates, err = appitempaging.CandidatesFromTurns(page.Data)
		if err != nil {
			return appwire.SessionFetchResponse{}, err
		}
		if len(candidates) > 0 && appitempaging.ComparePosition(candidates[len(candidates)-1].Position, before) >= 0 {
			return appwire.SessionFetchResponse{}, appwire.TranscriptItemCursorStale()
		}
		for _, candidate := range candidates {
			if candidate.Position == cursor.Position {
				return appitempaging.BuildFetchResponse(candidate.Item, identity, cursor)
			}
		}
	}
	return appwire.SessionFetchResponse{}, appwire.ItemUnreachableOnCompat()
}

// compatRecoveryHistoryMatches reports whether a compatibility recovery page
// still comes from the history the fetch started against. A legacy peer may omit
// the fields it does not stamp, and a missing side is not evidence of movement;
// a present incarnation or epoch that differs is.
func compatRecoveryHistoryMatches(want appsource.HistoryIdentity, got appsource.HistoryIdentity) bool {
	if want.Snapshot != nil && got.Snapshot != nil && want.Snapshot.Incarnation != got.Snapshot.Incarnation {
		return false
	}
	if want.Epoch != 0 && got.Epoch != 0 && want.Epoch != got.Epoch {
		return false
	}
	return true
}

// hubCompatFetchPageLimit bounds compatibility fetch recovery against an old
// peer after newer arrivals move the addressed item out of its legacy page.
const hubCompatFetchPageLimit = 8

func sourceAdvertisesPageBefore(source appsource.Source, ref string) bool {
	cached, ok := source.(appsource.CachedThreadCapabilitySource)
	if !ok {
		return false
	}
	capabilities, known := cached.CachedThreadCapabilities(ref, "")
	return known && capabilities.PageBefore
}

func fetchSavedTranscriptItem(
	ctx context.Context,
	cfg hubcore.WebConfig,
	ref string,
	journal string,
	identity appitempaging.CursorIdentity,
	cursor appitempaging.FetchCursor,
) (appwire.SessionFetchResponse, error) {
	// The cursor binds the ref the client requested, but that ref can outlive
	// the session it was minted for. journal is the session that answered the
	// read which minted this cursor, so the fetch opens it; the ref still
	// decides whether this hub's saved index answers at all.
	params := namedSessionParams(appwire.ThreadReadParams{Ref: ref, ThreadID: journal})
	entry, ok := pastEntryForRead(cfg, params)
	if !ok {
		entry, ok = derivedEntryForFollowUp(ctx, cfg, params)
	}
	if !ok {
		return appwire.SessionFetchResponse{}, appwire.TranscriptItemCursorStale()
	}
	var response appwire.SessionFetchResponse
	err := withPastTranscriptIndex(ctx, entry, func(index *transcriptindex.Index) error {
		incarnation, err := index.Incarnation()
		if err != nil {
			return err
		}
		sourceIncarnation, ok := appwire.ThreadWindowSourceIncarnation(identity.Incarnation)
		if !ok || sourceIncarnation != incarnation {
			return appwire.TranscriptItemCursorStale()
		}
		candidate, err := index.CandidateAt(cursor.Position)
		if err != nil {
			return err
		}
		response, err = appitempaging.BuildFetchResponse(candidate.Item, identity, cursor)
		return err
	})
	return response, err
}

// fitDiscoveryResponse drops trailing discovery rows, and their status
// follow-ups, until the Manager response fits the bounded result. Creation
// order and the row-count default already bound the page; fitting here counts
// the envelope, the actor, and one follow-up per row. Only a page whose first
// row alone overruns refuses, so a caller never gets an empty page it cannot
// advance from.
func fitDiscoveryResponse(response *appwire.SessionOperationResponse) error {
	if response.Discover == nil {
		return nil
	}
	page := response.Discover.Threads.Data
	if len(page) == 0 {
		return nil
	}
	more := response.Discover.Threads.NextCursor != ""
	followUps := response.FollowUps
	for keep := len(page); keep >= 1; keep-- {
		discovery := *response.Discover
		discovery.Threads.Data = page[:keep]
		discovery.Threads.NextCursor = ""
		if more || keep < len(page) {
			discovery.Threads.NextCursor = encodeDiscoveryCursor(page[keep-1])
		}
		response.Discover = &discovery
		response.FollowUps = followUps[:keep]
		raw, err := json.Marshal(response)
		if err != nil {
			return err
		}
		if len(raw) <= managerReadMaxJSONBytes {
			return nil
		}
	}
	return appwire.InvalidRequest("Manager read exceeds bounded result; no data returned")
}

func statusFollowUp(ref string) appwire.SessionStatusFollowUp {
	return appwire.SessionStatusFollowUp{Tool: "job_status", Arguments: appwire.SessionStatusArguments{Hub: appwire.SessionStatusTarget{Ref: ref}}}
}

// liveReadAttempts bounds the live reads a read may make before the hub
// considers the saved transcript. A live source that fails one read is not
// gone: answering with the persisted transcript would hand the caller a
// daemonless projection — no mutation authority, no published provenance —
// that reads exactly like a replaced manager.
const liveReadAttempts = 3

// liveReadRetryDelay paces the second retry. The first retry is immediate: a
// route-publication race clears at once, while a retried read that must
// reconnect gets the relay's own retry floor.
const liveReadRetryDelay = relayRetryMinDelay

// liveReadRetryBudget bounds everything the retry adds to one read. The
// caller's ownership recovery still performs its own live read before the
// saved transcript, and the web client's thread/read deadline is far shorter
// than several slow live reads, so a slow failure must fall through instead of
// tripling it.
const liveReadRetryBudget = 2 * time.Second

// liveThreadRead reads the live source, retrying a failed read before the
// caller decides whether the saved transcript may answer instead. The retry is
// bounded by liveReadAttempts, honors the request's cancellation, and applies
// only where a failure would otherwise be answered with the saved transcript
// silently (see savedFallbackAnswers). Each attempt acquires the relay again,
// so a dropped daemon connection reconnects; the caller's ownership recovery
// still runs once the attempts or the budget are spent.
func liveThreadRead[T any](
	ctx context.Context,
	relays *hubRelay,
	source appsource.Source,
	params appwire.ThreadReadParams,
	read func(context.Context) (T, error),
) (T, error) {
	if !savedFallbackAnswers(source, params) {
		return read(ctx)
	}
	var zero T
	started := time.Now()
	var err error
	for attempt := range liveReadAttempts {
		readCtx, cancel := ctx, func() {}
		if attempt > 1 {
			remaining := liveReadRetryBudget - time.Since(started)
			if remaining <= 0 {
				break
			}
			if waitErr := relays.retryClock.Wait(ctx, min(liveReadRetryDelay, remaining)); waitErr != nil {
				return zero, waitErr
			}
		}
		if attempt > 0 {
			remaining := liveReadRetryBudget - time.Since(started)
			if remaining <= 0 {
				break
			}
			readCtx, cancel = context.WithTimeout(ctx, remaining)
		}
		read, readErr := read(readCtx)
		cancel()
		if readErr == nil {
			return read, nil
		}
		if ctx.Err() != nil {
			return zero, ctx.Err()
		}
		if params.LiveOnly && err != nil && errors.Is(readErr, context.DeadlineExceeded) {
			// The retry attempt died on the budget while the previous attempt's
			// failure was retryable. Keep that failure: the caller's context is
			// still live, and replacing it with DeadlineExceeded would turn a
			// transient outage into a terminal one. A terminal verdict that
			// happened to land as the deadline fired is not a budget death and
			// is returned below.
			return zero, err
		}
		err = readErr
		if !retryableLiveReadFailure(err) {
			return zero, readErr
		}
	}
	return zero, err
}

// liveReadDaemonless reports a successful read answered from persisted history
// rather than a live daemon. Every saved response carries the daemonless boot
// generation; the authority fallback covers an older peer that omits it. It
// keeps Manager so a live descendant read, which is never authoritative, is not
// mistaken for saved history.
func liveReadDaemonless(read appwire.ThreadReadResponse) bool {
	return read.BootGeneration == appwire.DaemonlessBootGeneration ||
		(!read.Thread.Evener.MutationStateAuthoritative && read.Thread.Evener.Manager)
}

// savedFallbackReadParams is the request copy a saved-index fallback uses on a
// live-read failure or an empty live page: no held snapshot, a full-body window,
// and the legacy 40-item bound. Both branches use the same shape so a fallback
// page is always bounded and additive.
func savedFallbackReadParams(params appwire.ThreadReadParams) appwire.ThreadReadParams {
	fallback := params
	fallback.HeldSnapshot = nil
	fallback.ItemsView = string(appwire.TurnItemsViewFull)
	// Capped at 40, not forced to it: a caller's default or smaller page stays
	// as requested so the window view fence it mints still matches the
	// continuation request, which carries the original limit.
	if fallback.ItemLimit > appwire.TranscriptItemPageLimit {
		fallback.ItemLimit = appwire.TranscriptItemPageLimit
	}
	return fallback
}

// needsOwnSavedReadShape reports whether the fallback request copy would change
// the page the caller asked for. A request the copy already leaves equivalent
// (full view, legacy item bound, no held snapshot) is a bounded additive page,
// so a successful saved answer needs no ownership check to keep its shape.
func needsOwnSavedReadShape(params appwire.ThreadReadParams) bool {
	view := params.ItemsView
	if view == "" {
		view = string(appwire.TurnItemsViewFull)
	}
	return view != string(appwire.TurnItemsViewFull) ||
		params.ItemLimit > appwire.TranscriptItemPageLimit ||
		params.HeldSnapshot != nil
}

// withoutHeldHistoryFlags clears the outline delta markers a saved fallback
// must never carry: a fallback page is a full-body window, so it neither
// answers a held snapshot nor replaces one.
func withoutHeldHistoryFlags(response appwire.ThreadReadResponse) appwire.ThreadReadResponse {
	response.DeltaOnly = false
	response.ReplacedHeldHistory = false
	return response
}

// enrichChangedItems runs the source's image passes over the items an outline
// delta reports. A remote source has its hub-relative routes stripped; a local
// source gets the sha route and the file-backed outline metadata resolved.
func enrichChangedItems(source appsource.Source, thread appwire.Thread, changes *appwire.HistoryChanges) *appwire.HistoryChanges {
	if changes == nil || len(changes.Items) == 0 {
		return changes
	}
	carrier := thread
	carrier.Turns = []appwire.Turn{{Items: changes.Items}}
	carrier = enrichSourcedThreadImages(source, carrier)
	changes.Items = carrier.Turns[0].Items
	return changes
}

// liveReplyOwner reports the identity a successful LIVE reply established for a
// thread - its boot generation and the epoch the reply was projected under -
// and UnknownOwnerBootGeneration when the reply establishes no owner.
//
// This is the identity a later failure of the same read needs to carry. A live
// daemon that answers with its own boot token and no items has NAMED itself:
// the client can then retire the sequence it holds from the daemon that reply
// replaced instead of keeping it, where an ownerless token would tell the
// client nothing and leaving the outgoing sequence in place lets it outrank the
// replacement's first update.
//
// The saved-history tokens are not owners: `daemonless` is the hub answering
// from the transcript, and `unknown-owner` is the explicit refusal to claim
// one. An empty token is a peer too old to stamp anything. Both are reported
// as `unknown-owner`, so a failure stamped with this identity claims only what
// the reply established.
func liveReplyOwner(read appwire.ThreadReadResponse) (string, uint64) {
	if liveReadDaemonless(read) {
		return appwire.UnknownOwnerBootGeneration, 0
	}
	switch read.BootGeneration {
	case "", appwire.UnknownOwnerBootGeneration, appwire.DaemonlessBootGeneration:
		return appwire.UnknownOwnerBootGeneration, 0
	}
	return read.BootGeneration, read.Epoch
}

// savedFallbackAnswers reports whether a failed live read here is answered from
// the persisted transcript instead of surfacing its error: every
// non-subscribing read, and a subscribing read from a source without an atomic
// live handoff.
func savedFallbackAnswers(source appsource.Source, params appwire.ThreadReadParams) bool {
	if !params.Subscribe {
		return true
	}
	_, atomic := source.(appsource.RelaySessionSource)
	return !atomic
}

// retryableLiveReadFailure reports whether another live read could succeed: the
// relay or the daemon link was unavailable, or the source named the failure
// retryable. A dead or deleted session, a protocol refusal, a daemon that
// cannot initialize, and any failure the request context already ended are
// terminal.
func retryableLiveReadFailure(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if isDeadSessionError(err) || isTargetDeletedError(err) {
		return false
	}
	var mismatch appwire.ProtocolVersionMismatchError
	var initialize appsource.DaemonInitializeError
	if errors.As(err, &mismatch) || errors.As(err, &initialize) {
		return false
	}
	var wire appwire.WireError
	if !errors.As(err, &wire) {
		return true
	}
	if data, ok := appwire.DecodedErrorData(wire.Data); ok && data.RetryDisposition == appwire.RetryDispositionAutomatic {
		return true
	}
	return isSessionUnavailableError(err)
}

func sourceAdvertisesWindowRead(ctx context.Context, source appsource.Source, ref, threadID string) bool {
	if cached, ok := source.(appsource.CachedThreadCapabilitySource); ok {
		capabilities, known := cached.CachedThreadCapabilities(ref, threadID)
		return known && capabilities.WindowRead
	}
	listed, err := source.ListThreads(ctx, appwire.ThreadListParams{})
	if err != nil {
		return false
	}
	for _, thread := range listed.Data {
		if ref != "" && thread.Evener.Ref != ref {
			continue
		}
		if ref == "" && threadID != "" && thread.ID != threadID && thread.SessionID != threadID {
			continue
		}
		return thread.Evener.Capabilities.WindowRead
	}
	return false
}

func compatibilityItemCandidateResultForRead(
	ctx context.Context,
	source appsource.Source,
	params appwire.ThreadReadParams,
	response appwire.ThreadReadResponse,
) (transcriptItemCandidateResult, error) {
	if legacy, ok := source.(appsource.LegacyPageCandidateSource); ok {
		result, err := legacy.ItemCandidatesFromLegacyPage(ctx, params, response)
		if err != nil {
			return transcriptItemCandidateResult{}, err
		}
		converted := transcriptItemCandidateResultFromSource(result)
		if params.TurnWindow == nil {
			return converted, nil
		}
		return appendReadOverlayCandidates(converted, response)
	}
	return sourceItemCandidateResultForRead(ctx, source, params, response)
}

func refreshReadRoster(ctx context.Context, roster *hubcore.Roster, resumePhase string) error {
	appserver.MarkSlowRead(ctx, "roster", appwire.Ref{})
	defer appserver.MarkSlowRead(ctx, resumePhase, appwire.Ref{})
	return hubRosterRefresh(ctx, roster)
}

// resolveReadSource resolves the source a thread/read reads from, refreshing the
// roster and resolving once more when a transient failure would otherwise answer
// from the persisted transcript. That saved projection carries no mutation
// authority and no provenance, so a client reads it as a replaced manager. The
// refresh opens a window for a registration this read raced to land; it does not
// register sources itself. The retry runs under the deletion fence again, so a
// deletion that begins during the refresh is still terminal. A resolution that
// stays broken keeps today's error, and the caller's saved-history fallback is
// unchanged.
func resolveReadSource(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.ThreadReadParams) (appsource.Source, error) {
	source, err := sourceForThreadWithDeletionFence(ctx, cfg, sources, params.Ref, params.ThreadID)
	if !readSourceRetryable(cfg, sources, params, err) {
		return source, err
	}
	// The refresh paces the retry: it leaves the window a registration that lost
	// the race with this read needs to land. Its own failure is not reported —
	// this branch's answer is the saved history below, and an unrelated refresh
	// error would replace readable history with an outage.
	_ = refreshReadRoster(ctx, cfg.Roster, "resolve")
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	retried, retryErr := sourceForThreadWithDeletionFence(ctx, cfg, sources, params.Ref, params.ThreadID)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if retryErr == nil || isTargetDeletedError(retryErr) {
		return retried, retryErr
	}
	return nil, err
}

// readSourceRetryable reports whether the read's failed source resolution is
// worth one more attempt after a roster refresh. A resolved source needs none. A
// target-deleted fence and a pending-ask page are terminal: the page names a
// live ask set that only a resolved source answers, and the fence must not be
// widened by another attempt. A live-only read has no saved answer to improve
// and never takes an unbudgeted ownership refresh. A hub with no roster or no
// source registry has nothing to refresh.
func readSourceRetryable(cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.ThreadReadParams, err error) bool {
	if err == nil || cfg.Roster == nil || sources == nil || params.LiveOnly {
		return false
	}
	if isTargetDeletedError(err) || params.IsPendingAskPage() {
		return false
	}
	// The live-read classifier answers the same question for a resolution
	// failure — could another attempt succeed — and its terminal verdicts (a
	// canceled request, a refused protocol, a dead session) are no more
	// retryable here. A resolution that fails because nothing is registered is
	// not a wire error, which is exactly what it treats as transient.
	return retryableLiveReadFailure(err)
}

func markHistoryTarget(ctx context.Context, ref, threadID string) {
	appserver.MarkSlowReadTarget(ctx, normalizedAdmissionRef(appwire.ThreadReadParams{Ref: ref, ThreadID: threadID}))
}

func (o *sessionOperations) Read(ctx context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
	markHistoryTarget(ctx, params.Ref, params.ThreadID)
	if params.FetchCursor != "" {
		if response, ok, err := o.retainedFetchRead(ctx, params); ok {
			return response, err
		}
	}
	// An ordinary thread/read retains its default downstream subscription when
	// the source hands off a live relay. Internal Manager snapshot reads call
	// read(..., false) directly and do not capture.
	//
	// A bridge-origin read is snapshot intent by construction: the remote hub's
	// source strips the subscribe flag before forwarding (a remote
	// subscription is created only by its explicit subscribe path), so
	// capturing here would register a daemon-side feed and a
	// bridge-connection subscription no hub owns a consumer for and no side
	// can retire.
	if hostRoutingOrigin(ctx) == hostRoutingOriginBridge && !params.Subscribe {
		// Manager needs a snapshot for serving facts and the execution frontier.
		// Normalization keeps its diagnostics preference in the request context.
		if appserver.IsMessageWindowSnapshot(ctx, params) {
			ctx, timing := startMessageWindowTiming(ctx)
			read, err := o.readCore(ctx, params, false, readMessageWindow)
			// The bridge owns the selection even if its source supplied a full
			// snapshot. Leave the source's overlay intact for other readers.
			read.Thread.Evener.Diagnostics = nil
			read.Overlay = slices.Clone(read.Overlay)
			appwire.ProjectMessageOverlay(read.Overlay)
			timing.log(o.relays, read.Thread.Turns, err != nil)
			return read, err
		}
		return o.read(ctx, params, false)
	}
	return o.read(ctx, params, true)
}

type metadataReadKey struct{}

// withMetadataRead marks a read as a metadata preview, which never serves the
// saved harness failure, so the saved projection does not load it.
func withMetadataRead(ctx context.Context) context.Context {
	return context.WithValue(ctx, metadataReadKey{}, true)
}

func isMetadataRead(ctx context.Context) bool {
	return ctx.Value(metadataReadKey{}) == true
}

// readMetadata answers evener/thread/metadata/read with one non-subscribing
// metadata snapshot (without turns, overlays, or diagnostics). It reuses the
// shared read ladder (validation, deletion fence, roster/restart recovery,
// saved-history fallback, and response normalization) in readDirectSnapshot mode so
// live sources read with Subscribe:false without spawning or mutating any hub
// relay session.
func (o *sessionOperations) readMetadata(ctx context.Context, params appwire.ThreadMetadataReadParams) (appwire.ThreadReadResponse, error) {
	ref := strings.TrimSpace(params.Ref)
	if ref == "" {
		return appwire.ThreadReadResponse{}, appwire.InvalidParams("ref required")
	}
	// Omit ThreadContentParams (such as includeDiagnostics) from the wire read:
	// older daemons decode ThreadReadParams strictly and reject unknown fields,
	// while the response filter below strips turns, overlays, and diagnostics.
	readParams := appwire.ThreadReadParams{
		Ref:          ref,
		IncludeTurns: false,
		Subscribe:    false,
	}
	resp, err := o.readCore(withMetadataRead(ctx), readParams, false, readDirectSnapshot)
	if err != nil {
		return appwire.ThreadReadResponse{}, err
	}
	// Saved-history fallback and older daemons can still populate content
	// fields; strip them here so metadata previews never carry turns, overlays,
	// diagnostics, or the harness failure report (which holds harness stderr).
	resp.Thread.Turns = nil
	resp.Overlay = nil
	resp.Thread.Evener.Diagnostics = nil
	resp.Thread.Evener.HarnessFailure = nil
	resp.Thread.Evener.HarnessFailureText = ""
	resp.Thread.Evener.LatestExecutionTurnID = ""
	return resp, nil
}

// retainedFetchRead answers ref-based fetch-cursor reads before the ordinary
// read path. A controller retaining a remote window's item asks the owning hub
// for the bytes behind the returned token; serving the retained entry, rather
// than a fresh source read, makes those bytes identical to the encoding the
// cursor named even if a file-backed descriptor changed meanwhile without an
// item-version change. A hub-compatibility cursor goes through fetch so its
// journal lookup and Before recovery follow the same path as Manager fetches.
// Local and saved-index cursors, and a remote-source token this hub no longer
// holds, fall through to the ordinary read unchanged.
func (o *sessionOperations) retainedFetchRead(ctx context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, bool, error) {
	if err := ctx.Err(); err != nil {
		return appwire.ThreadReadResponse{}, true, err
	}
	if err := appwire.ValidateThreadReadParams(params); err != nil {
		return appwire.ThreadReadResponse{}, true, err
	}
	if params.Ref == "" {
		return appwire.ThreadReadResponse{}, false, nil
	}
	if _, err := appwire.ParseRef(params.Ref); err != nil {
		return appwire.ThreadReadResponse{}, true, appwire.InvalidParams(err.Error())
	}
	cursor, identity, err := appitempaging.DecodeFetchCursorForRef(params.FetchCursor, params.Ref)
	if err != nil {
		return appwire.ThreadReadResponse{}, true, appwire.TranscriptItemCursorStale()
	}
	if cursor.Origin == appitempaging.FetchCursorOriginHubCompat {
		fetched, err := o.fetch(ctx, appwire.SessionFetchRequest{Ref: params.Ref, FetchCursor: params.FetchCursor})
		if err != nil {
			return appwire.ThreadReadResponse{}, true, err
		}
		return appwire.ThreadReadResponse{
			Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: identity.ThreadRef}},
			Fetch:  &fetched,
		}, true, nil
	}
	if cursor.Origin != appitempaging.FetchCursorOriginRemoteSource {
		return appwire.ThreadReadResponse{}, false, nil
	}
	if err := deletionFenceError(o.cfg, params.Ref, params.ThreadID, ""); err != nil {
		return appwire.ThreadReadResponse{}, true, err
	}
	canonical, ok := o.canonicalItemStore().borrow(cursor.Token)
	if !ok {
		return appwire.ThreadReadResponse{}, false, nil
	}
	fetch, err := appitempaging.BuildFetchResponseBytes(canonical, identity, cursor)
	if err != nil {
		return appwire.ThreadReadResponse{}, true, err
	}
	return appwire.ThreadReadResponse{
		Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: identity.ThreadRef}},
		Fetch:  &fetch,
	}, true, nil
}

func (o *sessionOperations) read(ctx context.Context, params appwire.ThreadReadParams, capture bool) (appwire.ThreadReadResponse, error) {
	return o.readCore(ctx, params, capture, readThread)
}

type threadReadMode uint8

const (
	readThread threadReadMode = iota
	readDirectSnapshot
	readMessageWindow
)

func (o *sessionOperations) readCore(ctx context.Context, params appwire.ThreadReadParams, capture bool, mode threadReadMode) (appwire.ThreadReadResponse, error) {
	appserver.MarkSlowRead(ctx, "resolve", appwire.Ref{})
	cfg, sources, relays := o.cfg, o.sources, o.relays
	if err := params.ValidateAnswerContinuation(); err != nil {
		return appwire.ThreadReadResponse{}, err
	}
	if err := appwire.ValidateThreadReadParams(params); err != nil {
		return appwire.ThreadReadResponse{}, err
	}
	itemLimit, err := normalizeTranscriptWindowItemLimit(params.TurnWindow, params.ItemLimit, params.ItemsView)
	if err != nil {
		return appwire.ThreadReadResponse{}, err
	}
	if params.Ref != "" {
		if _, err := appwire.ParseRef(params.Ref); err != nil {
			return appwire.ThreadReadResponse{}, appwire.InvalidParams(err.Error())
		}
	}
	// Deletion is authoritative even when unrelated daemon ownership
	// cannot be discovered. Keep the locked source check below as well:
	// deletion may begin after this early terminal check.
	if err := deletionFenceError(cfg, params.Ref, params.ThreadID, ""); err != nil {
		return appwire.ThreadReadResponse{}, err
	}
	ctx = renewSessionConnection(ctx, cfg, params.Ref, params.ThreadID)
	if cfg.Roster != nil {
		if _, required, ownershipErr := threadReadOwner(ctx, cfg, params.Ref, params.ThreadID); required || ownershipErr != nil {
			if err := refreshReadRoster(ctx, cfg.Roster, "resolve"); err != nil {
				// Refresh may fail on an unrelated marker. Recheck the target
				// before allowing its saved, non-authoritative projection.
				_, required, ownershipErr = threadReadOwner(ctx, cfg, params.Ref, params.ThreadID)
				if ctx.Err() != nil || (!required && !isDaemonDiscoveryError(ownershipErr)) {
					return appwire.ThreadReadResponse{}, appwire.Unavailable(err.Error())
				}
			}
		}
	}
	// Every saved path needs the attachment roots, including when no live
	// source resolves. Keep the message page's diagnostics preference there.
	savedParams := params
	if mode == readMessageWindow {
		savedParams.ThreadContentParams = appwire.MessageContent()
	}
	source, err := resolveReadSource(ctx, cfg, sources, params)
	if err != nil {
		if isTargetDeletedError(err) || params.IsPendingAskPage() {
			return appwire.ThreadReadResponse{}, err
		}
		resp, ok, pastErr := unavailableThreadReadResponseOwned(ctx, cfg, sources, savedParams, savedHistoryStampFor(ctx, cfg, params, err), func(options *transcriptWindowPackOptions) {
			o.retainCanonicalWindowOptions(options)
		})
		if pastErr != nil {
			return appwire.ThreadReadResponse{}, pastErr
		}
		if ok {
			return resp, nil
		}
		return appwire.ThreadReadResponse{}, err
	}
	if params.IsPendingAskPage() {
		// Pages name a live ask set. Saved history and relay subscriptions cannot
		// answer that request or establish its capability on an older daemon.
		row, err := source.ReadThread(ctx, appwire.ThreadReadParams{Ref: params.Ref, ThreadID: params.ThreadID})
		if err != nil {
			return appwire.ThreadReadResponse{}, err
		}
		if err := requireAskFenceSupport(row.Thread.Evener.Capabilities.AskFence); err != nil {
			return appwire.ThreadReadResponse{}, err
		}
		forward := params
		forward.LiveOnly = false
		page, err := source.ReadThread(ctx, forward)
		if err != nil {
			return appwire.ThreadReadResponse{}, err
		}
		if page.PendingAskPage == nil {
			return appwire.ThreadReadResponse{}, appwire.Unavailable("the target returned no pending ask page")
		}
		page.Thread = annotateThreadProject(page.Thread)
		page.Thread = applyHubCapabilities(cfg, page.Thread)
		page.RequestGeneration = params.RequestGeneration
		return page, nil
	}
	// LiveOnly is a hub-internal fallback decision. Never forward it to the
	// source: older daemons and remote hubs decode thread/read params strictly.
	sourceParams := params
	sourceParams.LiveOnly = false
	// A remote hub owns saved windows even when there is no live daemon.
	// Its roster matters only for deciding whether to rebuild a refused page.
	_, remoteHub := source.(*appsource.RemoteHubSource)
	remoteWindowRequest := remoteHub && params.TurnWindow != nil
	hubCompatibility := params.TurnWindow != nil && !remoteHub && !sourceAdvertisesWindowRead(ctx, source, params.Ref, params.ThreadID)
	if hubCompatibility {
		if params.TurnWindow.Latest <= 0 {
			if daemon, ok := source.(*appsource.LocalDaemonSource); ok {
				_, admissionErr := daemon.ResolveSubscriptionAdmission(params)
				if isDeadSessionError(admissionErr) {
					// The admission refusal is a local route miss, which also
					// happens for a confirmed incompatible owner the route
					// lookup skips. The roster decides whether that is absence.
					saved, found, savedErr := unavailableThreadReadResponseOwned(ctx, cfg, sources, savedParams, savedHistoryStampFor(ctx, cfg, params, admissionErr), func(options *transcriptWindowPackOptions) {
						o.retainCanonicalWindowOptions(options)
					})
					if savedErr != nil {
						return appwire.ThreadReadResponse{}, savedErr
					}
					if found {
						return saved, nil
					}
					return appwire.ThreadReadResponse{}, admissionErr
				}
			}
			return appwire.ThreadReadResponse{}, appwire.WindowUnsupportedOnDaemon()
		}
		sourceParams.ThreadWindowParams = appwire.ThreadWindowParams{}
		sourceParams.ItemLimit = appwire.TranscriptItemPageLimit
	}
	readSource := func(readCtx context.Context, target appsource.Source, readParams appwire.ThreadReadParams) (*hubThreadReadResult, error) {
		if mode == readDirectSnapshot {
			readParams.Subscribe = false
			var response appwire.ThreadReadResponse
			var err error
			if metaSource, ok := target.(appsource.ThreadMetadataReadSource); ok {
				response, err = metaSource.ReadThreadMetadata(readCtx, readParams.Ref)
			} else {
				response, err = target.ReadThread(readCtx, readParams)
			}
			if err != nil {
				return nil, err
			}
			if err := deletionFenceError(cfg, readParams.Ref, response.Thread.ID, ""); err != nil {
				return nil, err
			}
			// Strip turns early so metadata previews skip turn validation and
			// image enrichment, while preserving diagnostics through
			// mergePastThreadForRead so it does not rebuild them from disk only
			// for readMetadata to discard them.
			response.Thread.Turns = nil
			return &hubThreadReadResult{response: response}, nil
		}
		// Carry the conversation selection across a snapshot bridge as well
		// as on the owning hub's daemon read. The owner still packs the page.
		if mode == readMessageWindow && readParams.MessagesOnly() {
			readParams.ThreadContentParams = savedParams.ThreadContentParams
		}
		timing, _ := readCtx.Value(messageWindowTimingKey{}).(*messageWindowTiming)
		var started time.Time
		if timing != nil {
			started = time.Now()
		}
		result, err := relays.readThreadWithSubscription(readCtx, target, readParams, capture)
		if timing != nil {
			var turns []appwire.Turn
			var overlay []appwire.OverlayItem
			if result != nil {
				turns = result.response.Thread.Turns
				overlay = result.response.Overlay
			}
			timing.record(target, started, turns, overlay)
		}
		return result, err
	}
	readStart := relays.beginRead(ctx, source, sourceParams)
	read, err := liveThreadRead(ctx, relays, source, params, func(readCtx context.Context) (*hubThreadReadResult, error) {
		return readSource(readCtx, source, sourceParams)
	})
	remoteNeedsCompatibility := remoteWindowRequest &&
		((params.TurnWindow.Latest > 0 && isOlderPeerWindowRefusal(err)) || (err == nil && read.response.Window == nil)) &&
		!sourceAdvertisesWindowRead(ctx, source, params.Ref, params.ThreadID)
	if remoteNeedsCompatibility && params.TurnWindow.Latest > 0 {
		// An older remote hub cannot serve window fields for a live session.
		// Rebuild the latest window from its legacy pages, exactly as a local
		// older daemon's latest window is rebuilt; non-latest reads keep the
		// typed failure instead.
		if read != nil {
			read.finish(false)
			read = nil
		}
		hubCompatibility = true
		sourceParams.ThreadWindowParams = appwire.ThreadWindowParams{}
		sourceParams.ItemLimit = appwire.TranscriptItemPageLimit
		read, err = readSource(ctx, source, sourceParams)
	}
	if err == nil && params.LiveOnly && liveReadDaemonless(read.response) {
		// A remote hub that loses its daemon answers a non-subscribing read from
		// its saved transcript. LiveOnly is hub-internal and never crosses the
		// bridge, so that hop cannot refuse the answer; classify the daemonless
		// projection here, before the voice bridge's authority check treats it
		// as a replaced manager and closes. A live-only read against a genuinely
		// retired remote session now holds speech until resync or grant expiry
		// instead of closing immediately.
		err = appwire.RetryableSessionUnavailable("remote hub answered a live-only read with saved history")
	}
	if err != nil && params.TurnWindow != nil && !hubCompatibility && cfg.Roster != nil {
		if _, local := source.(*appsource.LocalDaemonSource); local {
			originalErr := err
			if read != nil {
				read.finish(false)
				read = nil
			}
			if refreshErr := refreshReadRoster(ctx, cfg.Roster, "hub"); refreshErr != nil {
				if ctx.Err() != nil {
					return appwire.ThreadReadResponse{}, ctx.Err()
				}
				return appwire.ThreadReadResponse{}, originalErr
			}
			if sourceAdvertisesWindowRead(ctx, source, params.Ref, params.ThreadID) {
				return appwire.ThreadReadResponse{}, originalErr
			}
			if params.TurnWindow.Latest <= 0 {
				return appwire.ThreadReadResponse{}, appwire.WindowUnsupportedOnDaemon()
			}
			hubCompatibility = true
			sourceParams.ThreadWindowParams = appwire.ThreadWindowParams{}
			sourceParams.ItemLimit = appwire.TranscriptItemPageLimit
			read, err = readSource(ctx, source, sourceParams)
		}
	}
	if err != nil {
		// A live-only read has no saved answer to recover, and its caller
		// classifies the retryable outage. Ownership recovery would run an
		// unbudgeted re-read and can replace that outage with a daemonless
		// Unavailable, which aborts the voice bridge's held speech.
		if params.LiveOnly {
			if read != nil {
				read.finish(false)
			}
			return appwire.ThreadReadResponse{}, err
		}
		recovered := false
		allowPast := allowsPastFallbackAfterLiveReadFailure(source, params, err)
		if _, local := localPastThreadID(params); local && cfg.Roster != nil && daemonOwnershipMayHaveChanged(err) {
			refreshErr := refreshReadRoster(ctx, cfg.Roster, "hub")
			_, required, ownershipErr := threadReadOwner(ctx, cfg, params.Ref, params.ThreadID)
			if ctx.Err() != nil {
				return appwire.ThreadReadResponse{}, ctx.Err()
			}
			if required {
				allowPast = true
				err = daemonRestartRequiredError(ctx, cfg, params.Ref, params.ThreadID, "")
			} else if isDaemonDiscoveryError(ownershipErr) {
				allowPast = true
			} else {
				if refreshErr != nil {
					return appwire.ThreadReadResponse{}, appwire.Unavailable(refreshErr.Error())
				}
				if ownershipErr != nil {
					return appwire.ThreadReadResponse{}, appwire.Unavailable(ownershipErr.Error())
				}
				// Discovery can publish a child that the first read could not
				// route. Re-resolve under the deletion fence, then use the same
				// live read and handoff once, without refreshing again on failure.
				refreshedSource, sourceErr := sourceForThreadWithDeletionFence(ctx, cfg, sources, params.Ref, params.ThreadID)
				if ctx.Err() != nil {
					return appwire.ThreadReadResponse{}, ctx.Err()
				}
				if isTargetDeletedError(sourceErr) {
					return appwire.ThreadReadResponse{}, sourceErr
				}
				if sourceErr != nil {
					err = sourceErr
				} else if daemon, ok := refreshedSource.(*appsource.LocalDaemonSource); ok {
					source = refreshedSource
					_, err = daemon.ResolveSubscriptionAdmission(params)
					if err == nil {
						read, err = readSource(ctx, source, sourceParams)
						recovered = err == nil
						// A refusal from the discovered owner is judged as a first
						// read's would be: that owner is serving the session.
						if isLiveOwnerAnswer(err) {
							allowPast = false
						}
					}
					if ctx.Err() != nil {
						if read != nil {
							read.finish(false)
						}
						return appwire.ThreadReadResponse{}, ctx.Err()
					}
					if isTargetDeletedError(err) {
						return appwire.ThreadReadResponse{}, err
					}
				}
			}
		}
		// Either attempt's failure can make the read eligible for saved history:
		// the first stays eligible if the discovered owner disappears before the
		// retry lands, and the retry can be what establishes that no daemon
		// serves the session.
		allowPast = allowPast || allowsPastFallbackAfterLiveReadFailure(source, params, err)
		if !recovered && allowPast {
			// A dead local route with the roster establishing absence is an
			// archived session, not a live read that failed: serve its saved
			// index without a live-read-failed fallback marker, and preserve
			// the request's own view/limits/held snapshot when requested.
			// Check roster absence only when the caller needs the archived read
			// shape or asked for ServingFacts; an ordinary saved fallback takes
			// no roster snapshot.
			wantAbsence := needsOwnSavedReadShape(params) || appwire.HistoryServingFactsRequested(ctx)
			absenceConfirmed := wantAbsence && threadReadAbsence(ctx, cfg, params)
			archived := needsOwnSavedReadShape(params) && absenceConfirmed
			fallbackParams := savedParams
			if !archived {
				fallbackParams = savedFallbackReadParams(savedParams)
			}
			saved, ok, pastErr := unavailableThreadReadResponseOwned(ctx, cfg, sources, fallbackParams, savedHistoryStampFor(ctx, cfg, params, err), func(options *transcriptWindowPackOptions) {
				o.retainCanonicalWindowOptions(options)
			})
			if pastErr != nil {
				return appwire.ThreadReadResponse{}, pastErr
			}
			if ok {
				if archived {
					return saved, nil
				}
				if absenceConfirmed {
					return withoutHeldHistoryFlags(saved), nil
				}
				return fallbackServingFacts(withoutHeldHistoryFlags(saved), "live-read-failed"), nil
			}
		}
		if !recovered {
			return appwire.ThreadReadResponse{}, err
		}
	}
	resp := read.response
	if appwire.HistoryServingFactsRequested(ctx) && (resp.ServingFacts == nil || resp.ServingFacts.ServedFrom == "") && source.ID() == appwire.LocalSourceID {
		resp.ServingFacts = &appwire.HistoryServingFacts{ServedFrom: "live-daemon", AsOf: time.Now().UTC().Format(time.RFC3339Nano), InstanceID: resp.Thread.Evener.InstanceID}
		read.response.ServingFacts = resp.ServingFacts
	}
	var compatibilityCandidates *transcriptItemCandidateResult
	if remoteNeedsCompatibility && !hubCompatibility && resp.Window == nil {
		read.finish(false)
		return appwire.ThreadReadResponse{}, appwire.WindowUnsupportedOnDaemon()
	}
	if hubCompatibility {
		loader, loadErr := newCompatibilityTranscriptWindowLoader(ctx, source, params, resp)
		if loadErr != nil {
			read.finish(false)
			return appwire.ThreadReadResponse{}, loadErr
		}
		loaded, loadErr := loader.load(ctx, params.TurnWindow)
		if loadErr != nil {
			read.finish(false)
			return appwire.ThreadReadResponse{}, loadErr
		}
		resp.Thread = loaded.Thread
		resp.OlderCursor = ""
		compatibilityCandidates = &loaded.Result
	}

	// Clear keeps the workspace ref. Enrich a ref-only read from the journal
	// of the session that answered, not the session that minted the ref.
	if source.ID() == appwire.LocalSourceID && strings.TrimSpace(params.ThreadID) == "" {
		savedParams.ThreadID = resp.Thread.SessionID
	}

	// A past session (a daemon that does not own the ref answers with an
	// empty live thread) gets its turns from the windowed past item page,
	// so that page runs BEFORE the merge and the merge never asks for the
	// full past-turn projection. The old order computed the O(transcript)
	// full projection first and then replaced its turns with this window,
	// making every click on a long session pay for a projection it
	// discarded in the same request.
	var pastPage *appwire.ThreadReadResponse
	if !params.LiveOnly && params.IncludeTurns && !resp.DeltaOnly && liveTurnsEmpty(resp.Thread.Turns) {
		fallbackParams := savedFallbackReadParams(savedParams)
		past, ok, pastErr := pastThreadItemReadResponseOwned(ctx, cfg, fallbackParams, func(options *transcriptWindowPackOptions) {
			o.retainCanonicalWindowOptions(options)
		})
		if pastErr != nil {
			read.finish(false)
			// The live reply that made this fallback necessary is EVIDENCE: it
			// answered with a boot token and no items, which is the thread's
			// serving daemon naming itself rather than the hub's own
			// transcript-only answer. Keep it. A client that has only the
			// enrichment's failure to go on cannot tell which source now owns
			// the thread, so it keeps the outgoing sequence and that sequence
			// can outrank the replacement's first update.
			//
			// Only an ownerless reply leaves the stamp at `unknown-owner`: the
			// daemonless token claims nobody serves the thread, which the live
			// reply has just contradicted, and the live token is the whole of
			// what this read established. The structured diagnostic is
			// preserved either way - only the identity it carries changes.
			owner, epoch := liveReplyOwner(resp)
			return appwire.ThreadReadResponse{}, appwire.WithHistoryReadIdentity(appserver.WireError(pastErr), owner, epoch)
		}
		if ok {
			pastPage = &past
		}
	}
	// The merge still supplies past turns when the item page could not (a
	// live source with candidates but no turns, or no past entry at all),
	// preserving the old includePastTurns decision exactly.
	wantPastTurns := !params.LiveOnly && params.IncludeTurns && !resp.DeltaOnly && pastPage == nil && len(resp.Thread.Turns) == 0
	// The saved page already projected this session, so the merge reuses it
	// instead of decoding meta.json again; the saved roots describe the same
	// session, so only the hub-owned capability bits are stamped on top.
	savedPageMerged := pastPage != nil && liveThreadCanMergeLocalPast(resp.Thread)
	if savedPageMerged {
		resp.Thread = mergeSavedPastThreadForRead(resp.Thread, *pastPage, wantPastTurns)
	} else {
		resp.Thread, err = mergePastThreadForRead(ctx, cfg, savedParams, resp.Thread, wantPastTurns)
	}
	resp.Thread = applyThreadResumeRequirement(ctx, cfg, params.Ref, params.ThreadID, resp.Thread)
	if err != nil {
		read.finish(false)
		return appwire.ThreadReadResponse{}, err
	}
	if params.ItemsView == appwire.ItemsViewOutline {
		resp.Thread.Evener.Diagnostics = slimOutlineDiagnostics(resp.Thread.Evener.Diagnostics)
	}
	if params.IncludeTurns && resp.DeltaOnly {
		resp.Changes = enrichChangedItems(source, resp.Thread, resp.Changes)
		resp.Thread.Turns = nil
	} else if params.IncludeTurns {
		if pastPage != nil {
			resp.Thread.Turns = pastPage.Thread.Turns
			resp.OlderCursor = pastPage.OlderCursor
			resp.Window = pastPage.Window
			resp.LatestExecutionTurnID = pastPage.LatestExecutionTurnID
			resp = withReadHistoryIdentity(resp, fallbackHistoryIdentity(read.response, *pastPage))
			resp = withoutHeldHistoryFlags(resp)
			resp.ServingFacts = fallbackServingFacts(*pastPage, "live-read-empty").ServingFacts
			if params.TurnWindow == nil {
				resp.Thread = enrichSourcedThreadImages(source, resp.Thread)
			}
		} else {
			latestExecutionTurnID := resp.LatestExecutionTurnID
			remote, remoteWindow := source.(*appsource.RemoteHubSource)
			if remoteWindow && params.TurnWindow != nil && resp.Window != nil && !hubCompatibility {
				// A current remote hub already applied this exact window and
				// RemoteHubSource re-owned every cursor in the controller namespace.
				// Packing its bounded page again loses continuation metadata and can
				// preserve an inner fetch cursor the controller cannot resolve.
				resp.Thread = enrichSourcedThreadImages(source, resp.Thread)
				if err := o.retainRemoteWindowItems(ctx, remote, params.Ref, strings.TrimSpace(params.ThreadID), resp.Thread); err != nil {
					read.finish(false)
					return appwire.ThreadReadResponse{}, err
				}
				resp.LatestExecutionTurnID = latestExecutionTurnID
			} else {
				var candidates transcriptItemCandidateResult
				var candidateErr error
				if compatibilityCandidates != nil {
					candidates = *compatibilityCandidates
				} else if hubCompatibility {
					candidates, candidateErr = compatibilityItemCandidateResultForRead(ctx, source, params, resp)
				} else {
					candidates, candidateErr = sourceItemCandidateResultForRead(ctx, source, params, resp)
				}
				if candidateErr != nil {
					read.finish(false)
					return appwire.ThreadReadResponse{}, candidateErr
				}
				pack := func(candidates transcriptItemCandidateResult, enrich func(appwire.ThreadReadResponse) (appwire.ThreadReadResponse, error)) (appwire.ThreadReadResponse, error) {
					if params.TurnWindow != nil {
						appliedBy, fetchOrigin := transcriptWindowOrigin(source, hubCompatibility)
						options := o.canonicalWindowOptions(
							source, resp.Thread, candidates, params.ThreadWindowParams, itemLimit,
							appliedBy, fetchOrigin, strings.TrimSpace(params.ThreadID),
						)
						configureTranscriptWindowResponseFit(&options, transcriptTurnsListParamsFromRead(params))
						return packThreadReadWindowItemCandidates(candidates, enrich, options)
					}
					return packThreadReadItemCandidatesWithOptions(candidates, enrich, packItemCandidatesOptions{
						requestedLimit: itemLimit,
						itemsView:      params.ItemsView,
						canonicalizeCandidates: func(window []appitempaging.TranscriptItemCandidate) ([]appitempaging.TranscriptItemCandidate, error) {
							return canonicalizeTranscriptItemCandidates(source, resp.Thread, window)
						},
					})
				}
				packed, packErr := pack(candidates, func(response appwire.ThreadReadResponse) (appwire.ThreadReadResponse, error) {
					response.Thread = threadWithPackedTurns(resp.Thread, response.Thread.Turns)
					return response, nil
				})
				if packErr != nil {
					read.finish(false)
					return appwire.ThreadReadResponse{}, packErr
				}
				resp = withReadHistoryIdentity(packed, read.response)
				resp.LatestExecutionTurnID = latestExecutionTurnID
				resp.Changes = withDroppedWindowItems(source, resp.Changes, candidates, resp.Thread)
			}
		}
	} else {
		// A live daemon's turns carry sha-addressed tool-result descriptors with
		// no route on them (the daemon does not serve the bytes; this hub does),
		// so the route is stamped here before the file-backed pass adds any
		// /doc/image descriptors of its own.
		resp.Thread = enrichSourcedThreadImages(source, resp.Thread)
	}
	// Canonical project identity belongs to the final response: stamping it
	// once here covers the live item page, the saved item-page merge and the
	// lean read, and stops the packer re-resolving it on every shrink.
	resp.Thread = annotateThreadProject(resp.Thread)
	// Local forks copy persisted history in the hub. A live daemon's
	// own unsupported fork flag does not describe this hub-owned action. A
	// response merged from the saved page already carries that page's roots, so
	// only the hub-owned capability bits are stamped on top.
	if savedPageMerged {
		resp.Thread = applyHubThreadFacts(ctx, cfg, resp.Thread)
	} else {
		resp.Thread = applyHubCapabilities(cfg, resp.Thread)
	}
	if daemon, ok := source.(*appsource.LocalDaemonSource); ok {
		if target, parseErr := appwire.ParseRef(resp.Thread.Evener.Ref); parseErr == nil {
			if supported, known := daemon.SessionToolsSupported(target); known {
				resp.TargetSessionToolsSupported = &supported
			}
		}
	}
	resp.RequestGeneration = params.RequestGeneration
	if err := appwire.ValidateThreadReadItemResponse(resp); err != nil {
		read.finish(false)
		return appwire.ThreadReadResponse{}, err
	}
	read.response = resp
	if !capture {
		if read.handoff != nil {
			if !read.handoff.Prepare() {
				read.finish(false)
				return appwire.ThreadReadResponse{}, appwire.RetryableSessionUnavailable("thread snapshot is unavailable")
			}
			if !read.finish(true) {
				return appwire.ThreadReadResponse{}, appwire.RetryableSessionUnavailable("thread snapshot is unavailable")
			}
		}
		return resp, nil
	}
	if read.handoff != nil {
		if !relays.captureThreadRead(ctx, params, read) {
			return appwire.ThreadReadResponse{}, appwire.RetryableSessionUnavailable("thread subscription is unavailable")
		}
	} else if params.AnswerContinuation == nil && sourceSupportsThreadRelay(source) && (params.Subscribe || relayOnThreadRead(source)) {
		// A source with no relay fan-out is never relayed, even for a
		// Subscribe read: startRelay calls SubscribeThread, so relaying one
		// would fail the read. Subscribing callers still get the snapshot.
		// An answer-continuation read is a verdict-only query: it must never
		// attach a relay, because SubscribeThread reissues the read with a
		// subscription the query's own validation forbids.
		if err := relays.startRelayAfterRead(ctx, source, sourceParams, resp.Thread, readStart); err != nil {
			return appwire.ThreadReadResponse{}, err
		}
	}
	return resp, nil
}

func liveTurnsEmpty(turns []appwire.Turn) bool {
	for _, turn := range turns {
		// Leave a missing turn ID for normal paging to validate.
		if turn.ID == "" || len(turn.Items) > 0 {
			return false
		}
	}
	return true
}
