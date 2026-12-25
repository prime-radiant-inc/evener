package hub

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/buildinfo"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/fspaths"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/execsupport/componentlog"
	"primeradiant.com/evener/internal/appitempaging"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/plugins"
)

// remoteHostSourceSeams are the per-host seams one remote hub source resolves
// through: the dialing client func, the attached-only client
// lookup, and the online signal. Startup reads them straight from WebConfig;
// the host manager carries the same seams in its own config.
type remoteHostSourceSeams struct {
	client           appsource.RemoteHubClientFunc
	clientIfAttached func(host string) (*appwire.Client, bool)
	online           func(host string) bool
}

// registerRemoteHubSource constructs and wires one remote host's appsource
// source and registers it — the one construction path startup
// (newHubSourceRegistry) and the runtime add (hubHostManager.registerSource)
// share, so a host added at runtime is wired exactly like a configured one.
// The non-dialing seams every non-explicit read path resolves through are
// set here: the attached-only client lookup and the attach handshake facts
// (component 05, §"Registration and default-source selection"). The online
// signal fails open when none is wired — the pre-06 default — so an
// explicitly attached host stays usable by every source-mediated call that
// gates on Online(), while hostRow never trusts the signal alone: its
// attached-client guard still decides Attached, so the fail-open default
// cannot render a channel-less row online.
//
// The identity generation is assigned in the remote-thread cache BEFORE the
// source becomes registry-visible: a refresh walk may enumerate the source
// the moment it is added, and the walk captures the source's generation
// immediately before it reads it, so every enumerable source must carry a
// generation from the instant it is enumerable, or the publish drops its
// rows as unowned. Configured hosts never pass through the host manager, so
// theirs is assigned on this path; the local source needs none — the walk
// skips it, so it can never own walk-published rows.
func registerRemoteHubSource(registry *appsource.Registry, cache *hubcore.RemoteThreadCache, host hostreg.Host, seams remoteHostSourceSeams) {
	source := appsource.NewRemoteHubSource(host.Name, host.Roots, seams.client)
	source.SetHostClientIfAttached(seams.clientIfAttached)
	source.SetHostOnline(func() bool {
		return seams.online == nil || seams.online(host.Name)
	})
	if cache != nil {
		cache.RegisterSource(host.Name)
	}
	registry.Add(source)
}

// newHubSourceRegistry builds the hub's sources over cfg.Roster. The hub always
// wires a roster (main.go). Without one there is no local source at all, so a
// lookup of a local ref fails as "source not found" rather than finding a
// source that lists nothing.
func newHubSourceRegistry(cfg hubcore.WebConfig) *appsource.Registry {
	registry := appsource.NewRegistry()
	roster := cfg.Roster
	if roster != nil {
		localEntries := newLocalRosterEntriesView(roster)
		local := appsource.NewLocalDaemonSourceWithEntries("local", localEntries.get, http.DefaultClient)
		// A daemon that leaves for good is announced by the roster, the one place
		// that sees its process or its file go; the relay tells that daemon's
		// subscribers to re-read.
		// The roster's resolved session id is passed along: a legacy entry names
		// no session of its own, and its relay session is keyed by the resolved one.
		// An archived session's scratch outlives a daemon still running at
		// archive time, so a daemon's exit kicks the reconcile that removes it.
		// A daemon that exited without teardown also leaves its background job
		// process groups running, so the same announcement reaps them (#4843).
		// The reap runs off this path because it reads journals and signals process
		// groups, and the announcement owes it no ordering; it is idempotent, so
		// one cut short by a hub exit is finished by the next start's sweep. It
		// comes before the restart, whose daemon may start jobs of its own.
		stillLive := sessionStillLive(roster)
		roster.SetOnSessionGone(func(gone hubcore.LiveEntry) {
			if cfg.Past != nil {
				indexDepartedConversation(cfg.Past, roster, gone)
			}
			local.AnnounceDaemonGone(gone.Entry, gone.SessionID)
			if cfg.ScratchReconcile != nil {
				cfg.ScratchReconcile()
			}
			go func() {
				reapDepartedSession(stillLive, cfg.ReapSessionJobs, gone)
				if cfg.RestartCrashed != nil {
					cfg.RestartCrashed(gone)
				}
			}()
		})
		registry.Add(local)
	}
	if len(cfg.RemoteHosts) > 0 {
		if cfg.RemoteHostClient == nil {
			names := make([]string, 0, len(cfg.RemoteHosts))
			for _, host := range cfg.RemoteHosts {
				names = append(names, host.Name)
			}
			hubLogFor(cfg).Info("remote hosts skipped (no SSH client wired): " + strings.Join(names, ", "))
		} else {
			for _, host := range cfg.RemoteHosts {
				registerRemoteHubSource(registry, cfg.RemoteThreadCache, host, remoteHostSourceSeams{
					client:           cfg.RemoteHostClient,
					clientIfAttached: cfg.RemoteHostClientIfAttached,
					online:           cfg.RemoteHostOnline,
				})
			}
		}
	}
	return registry
}

// indexDepartedConversation makes the index current for the conversation gone
// served. From here on the saved record alone says which session answers for it,
// so the index holds that record before anyone re-reads. A daemon that died
// inside a thread/clear announced no replacement; the marker it left names it.
func indexDepartedConversation(past *hubcore.PastIndex, roster *hubcore.Roster, gone hubcore.LiveEntry) {
	past.FindForRead(gone.SessionID)
	ref := hubcore.LiveRowRef(gone)
	for _, left := range roster.Listing() {
		if left.Crashed && hubcore.LiveRowRef(left) == ref {
			past.FindForRead(left.SessionID)
		}
	}
	if conversation, err := appwire.ParseRef(ref); err == nil {
		past.RefreshStatus(past.RootIndex().ConversationSessions(conversation.ThreadID)...)
	}
}

// localRosterEntriesView is the local source's shared display view of the
// roster. It builds the entries once per roster publication, so the source's
// readers - thread/list, every forwarded call's ref lookup, the relay
// reservation and the session-tools reconcile - derive from one snapshot
// instead of rebuilding the projection per call.
type localRosterEntriesView struct {
	roster *hubcore.Roster

	mu      sync.Mutex
	gen     uint64
	built   bool
	entries []appsource.LocalDaemonEntry
	builds  int
}

func newLocalRosterEntriesView(roster *hubcore.Roster) *localRosterEntriesView {
	return &localRosterEntriesView{roster: roster}
}

// get answers the source's entries from the roster's current publication.
//
// The publication and its listing are read together under the roster lock, so
// the generation never names a publication older than the entries served with
// it: a newer publication always rebuilds, and a reader that lost a race with
// the builder serves the entries of the publication it recorded. The entries
// are read-only to every caller.
func (v *localRosterEntriesView) get() []appsource.LocalDaemonEntry {
	live, gen := v.roster.ListSnapshot()
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.built && v.gen == gen {
		return v.entries
	}
	v.entries = localDaemonEntriesFromRoster(live)
	v.gen = gen
	v.built = true
	v.builds++
	return v.entries
}

// localDaemonEntriesFromRoster is the local source's display view of a roster's
// entries. Crashed roots remain visible but carry a discriminator that excludes
// them from live routes; in-process descendants are addressed through their
// owner's endpoint.
func localDaemonEntriesFromRoster(live []hubcore.LiveEntry) []appsource.LocalDaemonEntry {
	entries := make([]appsource.LocalDaemonEntry, 0, len(live))
	for _, item := range live {
		entry := appsource.LocalDaemonEntry{
			Entry:               item.Entry,
			SessionID:           item.SessionID,
			Status:              item.Status,
			ActiveTurnID:        item.ActiveTurnID,
			ActiveTurnStartedAt: item.ActiveTurnStartedAt,
			ProbeState:          item.ProbeState,
			Activity:            item.Activity,
			Crashed:             item.Crashed,
			PendingAsk:          item.PendingAsk,
			AwaitingAnswer:      item.AwaitingAnswer,
			Manager:             item.Manager,
			PendingEscalation:   item.PendingEscalation,
			PendingEscalations:  item.PendingEscalations,
			PendingQuestion:     item.PendingQuestion,
			PendingAskState:     appwire.ClonePendingAsk(item.PendingAskState),
			Failure:             item.Failure,
			RunningJobs:         item.RunningJobs,
			CompletedJobs:       item.CompletedJobs,
			Watches:             item.Watches,
			Capabilities:        item.Capabilities,
			CapabilitiesKnown:   item.CapabilitiesKnown,
			Subagents:           item.Subagents,
			LastTurnEndedAt:     hubcore.UnixMilliseconds(item.LastTurnEndedAt),
			LastMessage:         item.LastMessage,
			Tasks:               item.Tasks,
			CurrentModel:        item.CurrentModel,
		}
		entries = append(entries, entry)
		if item.Crashed {
			continue
		}
		// In-process descendants are addressed as their own AppWire threads,
		// served by their owner's daemon endpoint, but each alias is built
		// from only the fields it owns rather than a copy of the root with
		// the root-only ones cleared: a pending question, an approval, jobs,
		// the subagent tally, the turn end and the task list are all the
		// root's alone (a subagent never asks the user or escalates, and its
		// own diagnostics carry its own jobs where they belong), so an alias
		// row never has them to begin with, and a future root-only field
		// needs no clearing line added here (#2589).
		for _, childID := range item.RunningSubagentIDs {
			status := entry.Status
			// The child's own projected status when the daemon carries it —
			// inheriting the parent's status would render a settled delegate
			// as working (or vice versa). "" (old daemon) keeps the
			// inherited status, the pre-states behavior.
			if childState := strings.TrimSpace(item.RunningSubagentStates[childID]); childState != "" {
				status = childState
			}
			entries = append(entries, appsource.LocalDaemonEntry{
				Entry:          entry.Entry,
				SessionID:      childID,
				OwnerSessionID: entry.SessionID,
				Status:         status,
				// The alias carries the child's OWN watches, sampled by the
				// prober into ChildWatches: the root's Watches would put the
				// root's rows on the child row, losing the child's own.
				Watches:           appwire.CloneEvenerWatches(item.ChildWatches[childID]),
				Capabilities:      entry.Capabilities,
				CapabilitiesKnown: entry.CapabilitiesKnown,
				Failure:           appwire.CloneThreadFailure(item.ChildQuotaWaits[childID]), // the child's own usage-limit wait
				ReadOnlyAlias:     true,
			})
		}
	}
	return entries
}

var (
	resolveTurnStartSource = sourceForThread
	resumeTurnStartThread  = resumeTurnStartThreadResume
)

// resumeTurnStartThreadResume is the resume a failed turn/start runs before its
// one retry (the two call sites in the turn/start handler below). A turn/start
// the resume-only carve-out admitted IS the request whose send folds and owns
// the resume, so its resume runs explicit (non-automatic), which clears the
// ResumeRequired fence; every other turn/start keeps the automatic resume, and
// a session without a resume obligation is unchanged. See
// turnStartResumeExplicit and sessionAdmitsResumeRequired (app_sources.go).
func resumeTurnStartThreadResume(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.ThreadResumeParams) (appwire.ThreadResumeResponse, error) {
	if !params.Automatic && turnStartResumeExplicit(ctx, cfg, params.Ref, params.Session) {
		return resumeThread(ctx, cfg, sources, params, resumeBeforeSend, "")
	}
	return hubThreadAutoResume(ctx, cfg, sources, params)
}

type threadReadRelayPolicy interface {
	// RelayOnThreadRead reports whether a plain (non-Subscribe) thread/read
	// starts a relay. A Subscribe read still overrides it.
	RelayOnThreadRead() bool
}

// threadRelayCapableSource reports whether a source can serve thread relays at
// all. A source that cannot is never relayed, even for a Subscribe read:
// startRelay calls SubscribeThread, so relaying it would fail the read instead
// of returning the snapshot. Sources that implement only RelayOnThreadRead keep
// the Subscribe-overrides-plain-read policy.
type threadRelayCapableSource interface {
	SupportsThreadRelay() bool
}

func sourceSupportsThreadRelay(source appsource.Source) bool {
	if capable, ok := source.(threadRelayCapableSource); ok {
		return capable.SupportsThreadRelay()
	}
	return true
}

// threadReadLocalImagePolicy reports whether a source's threads describe files
// on this hub's own filesystem. A remote hub source serves its transcript but
// not its filesystem, so its CWDs and tool-argument paths name another machine.
type threadReadLocalImagePolicy interface {
	EnrichThreadFileBackedImages() bool
}

// enrichSourcedThreadImages stamps fetchable image URLs and, for a source whose
// files live on this hub, adds file-backed output-image descriptors by reading
// the session's working directory.
//
// A source whose images are not local is neither stamped nor enriched: the
// thread is returned with its remote-supplied image routes neutralized. Running
// the local file pass on a remote CWD would probe unrelated controller-local
// paths and could attach descriptors for files the thread never wrote, and
// stampThreadImageURLs mints this hub's sha-addressed /s/<session>/images/<sha>
// route, which handleSessionImage resolves against this hub's own Past index. A
// remote session is never in it, so a remote-supplied route would 404 (or, on a
// session-id collision, serve another session's bytes) once the browser
// requested it from this hub. Neutralizing it leaves the descriptor's SHA for
// the controller-side proxy that will resolve it, which is not yet part of this
// read path.
func enrichSourcedThreadImages(source appsource.Source, thread appwire.Thread) appwire.Thread {
	if !threadImagesLocal(source) {
		return stripRemoteImageRoutes(thread)
	}
	return enrichLocalSourcedThreadImages(thread)
}

// threadImagesLocal reports whether a source's threads describe files on this hub's
// own filesystem. A source that does not implement the policy serves this hub's own
// sessions, so its threads are local.
func threadImagesLocal(source appsource.Source) bool {
	if policy, ok := source.(threadReadLocalImagePolicy); ok {
		return policy.EnrichThreadFileBackedImages()
	}
	return true
}

// enrichLocalSourcedThreadImages runs the two image passes that need this hub's own
// view of the thread: the sha-addressed route stamp, which is minted from the
// session id, and the file-backed pass, which reads the thread's CWD here.
func enrichLocalSourcedThreadImages(thread appwire.Thread) appwire.Thread {
	thread = stampThreadImageURLs(thread)
	return enrichThreadFileBackedOutputImages(thread)
}

// stripRemoteImageRoutes removes hub-relative image routes from a thread whose
// images live on another hub. A relative route is meaningful only against the
// origin that minted it: left on a remote thread, it would make the browser
// request this hub's own route for a session this hub does not have. The remote
// hub mints both /s/<session>/images/<sha> (stamped by stampThreadImageURLs) and
// /doc/image?session=<session>&path=<rel> (attached to file-backed output images
// by outputImagesForToolCall/resolveOutputImageFile), so any root-relative path
// that still names a bare session must be neutralized, not just the /s/... one.
// External URLs and data: URLs are untouched, because the browser resolves them
// against their own origin.
//
// A route whose session id already names another source (`<sourceID>:<session>`)
// is the exception: the source's own outbound translation writes it as the
// host-qualified controller route this hub serves by proxying to that host (see
// appsource's image URL visitor), so neutralization must leave it alone. Only a
// route still naming a bare session — one the remote hub minted for itself — is
// removed.
func stripRemoteImageRoutes(thread appwire.Thread) appwire.Thread {
	for turnIndex := range thread.Turns {
		items := thread.Turns[turnIndex].Items
		for itemIndex := range items {
			for imageIndex := range items[itemIndex].Images {
				if isHubRelativeImageRoute(items[itemIndex].Images[imageIndex].URL) &&
					!hostQualifiedImageRoute(items[itemIndex].Images[imageIndex].URL) {
					items[itemIndex].Images[imageIndex].URL = ""
				}
			}
			for imageIndex := range items[itemIndex].OutputImages {
				if isHubRelativeImageRoute(items[itemIndex].OutputImages[imageIndex].URL) &&
					!hostQualifiedImageRoute(items[itemIndex].OutputImages[imageIndex].URL) {
					items[itemIndex].OutputImages[imageIndex].URL = ""
				}
			}
		}
	}
	return thread
}

// hostQualifiedImageRoute reports whether raw is a controller image route whose
// session id already names another source, in the host-qualified form
// `/s/<sourceID>:<session>/images/<sha>` or
// `/doc/image?session=<sourceID>:<session>`. Such a route is one this hub serves
// by proxying to the owning host, so it is not a route the remote hub minted for
// itself and must not be neutralized. The grammar lives with the visitor that
// writes those routes, so the two cannot drift.
func hostQualifiedImageRoute(raw string) bool {
	return appsource.HostQualifiedControllerImageRoute(raw)
}

// isHubRelativeImageRoute reports whether raw is an origin-relative image route
// of the form a hub mints for itself, e.g. /s/<session>/images/<sha> or
// /doc/image?session=<session>&path=<rel>. A leading slash makes a URL resolve
// against the serving origin, so it is meaningful only on the hub that minted
// it. A network-path reference (//host/...) and scheme URLs (http:, https:,
// data:, ...) name their own origin and are left untouched.
func isHubRelativeImageRoute(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	return strings.HasPrefix(trimmed, "/") && !strings.HasPrefix(trimmed, "//")
}

func relayOnThreadRead(source appsource.Source) bool {
	if policy, ok := source.(threadReadRelayPolicy); ok {
		return policy.RelayOnThreadRead()
	}
	return true
}

// withReadHistoryIdentity gives response, packed by the hub, the history
// identity of the read its items came from: what the client merges or
// replaces by.
func withReadHistoryIdentity(response, from appwire.ThreadReadResponse) appwire.ThreadReadResponse {
	response.TargetSessionToolsSupported = from.TargetSessionToolsSupported
	response.BootGeneration = from.BootGeneration
	response.Epoch = from.Epoch
	response.Snapshot = from.Snapshot
	response.Overlay = from.Overlay
	response.Authoritative = from.Authoritative
	response.Changes = from.Changes
	response.ServingFacts = from.ServingFacts
	// The held-snapshot verdict describes the read that produced these items:
	// a delta stays a delta, and a replacing window stays a replacement.
	response.DeltaOnly = from.DeltaOnly
	response.ReplacedHeldHistory = from.ReplacedHeldHistory
	return response
}

// fallbackHistoryIdentity is the identity of a live read whose items the hub
// filled from the transcript because the source returned none. A daemon that
// serves the thread's history (it names a boot generation) still streams it,
// so the response merges under the daemon's generation and epoch rather than
// replacing as a daemonless read would; the transcript's snapshot stands in
// when the daemon named none. Otherwise nothing serves the thread's history
// and the transcript read is daemonless.
func fallbackHistoryIdentity(live, past appwire.ThreadReadResponse) appwire.ThreadReadResponse {
	if live.BootGeneration == "" {
		return past
	}
	if live.Snapshot == nil {
		live.Snapshot = past.Snapshot
	}
	return live
}

// withDroppedWindowItems adds to a source read's changes the window items
// this hub's packer dropped for size. The source subtracted its own window
// from its changes, so a changed item it returned in the window that the
// packer then dropped would otherwise reach the client in neither: the
// response is authoritative only from its first returned position, and a
// held copy of the item would stay stale. A read with no changes replaces
// whole history and needs none.
func withDroppedWindowItems(source appsource.Source, changes *appwire.HistoryChanges, window transcriptItemCandidateResult, packed appwire.Thread) *appwire.HistoryChanges {
	if changes == nil {
		return nil
	}
	kept := map[string]bool{}
	for _, turn := range packed.Turns {
		for _, item := range turn.Items {
			kept[item.TranscriptKey] = true
		}
	}
	var dropped []appwire.ThreadItem
	for _, candidate := range window.Candidates.Candidates {
		if !kept[candidate.Item.TranscriptKey] {
			dropped = append(dropped, candidate.Item)
		}
	}
	if len(dropped) == 0 {
		return changes
	}
	// The image passes work on a thread's turns; the dropped items ride in
	// one carrier turn through them, as the window's own items did.
	carrier := enrichSourcedThreadImages(source, appwire.Thread{
		ID: packed.ID, SessionID: packed.SessionID, CWD: packed.CWD,
		Turns: []appwire.Turn{{Items: dropped}},
	})
	return &appwire.HistoryChanges{Turns: changes.Turns, Items: append(append([]appwire.ThreadItem(nil), changes.Items...), carrier.Turns[0].Items...)}
}

// listItemTurns returns a packed item-mode page when the source has item
// candidates or when its source page contains data. A legacy source with
// no data or a ListTurns error is left for the caller's saved-transcript
// fallback; candidate and packing errors are terminal just as they are for a
// native ItemCandidateSource.
func listItemTurns(
	ctx context.Context,
	source appsource.Source,
	params appwire.ThreadTurnsListParams,
	log *slog.Logger,
) (appwire.ThreadTurnsListResponse, bool, error) {
	// The request's view selects the limit and the packer's selection mode. The
	// legacy empty view still forwards the fragment view a source expects. A
	// native source decodes the cursor it minted from the requested view, so
	// keep that view; every other page is a fragment page, and a legacy source
	// only ever serves fragments.
	itemsView := params.ItemsView
	_, nativeSource := source.(appsource.ItemCandidateSource)
	if !nativeSource {
		itemsView = ""
	}
	itemLimit, err := appwire.NormalizeTranscriptItemLimitForView(params.ItemLimit, itemsView)
	if err != nil {
		return appwire.ThreadTurnsListResponse{}, true, err
	}
	if itemsView == "" {
		params.ItemsView = string(appwire.TurnItemsViewFragment)
	}
	var live appwire.ThreadTurnsListResponse
	var candidates transcriptItemCandidateResult
	if nativeSource {
		candidates, err = sourceItemCandidateResultForList(ctx, source, params, live)
		if err != nil {
			return appwire.ThreadTurnsListResponse{}, true, err
		}
	} else {
		live, err = source.ListTurns(ctx, params)
		if err != nil || len(live.Data) == 0 {
			return live, false, err
		}
		candidates, err = sourceItemCandidateResultForList(ctx, source, params, live)
		if err != nil {
			return appwire.ThreadTurnsListResponse{}, true, err
		}
	}

	meta, metaErr := source.ReadThread(ctx, appwire.ThreadReadParams{Ref: params.Ref, ThreadID: params.ThreadID, IncludeTurns: false})
	if metaErr != nil && log != nil {
		log.Info("thread turns metadata enrichment unavailable", "err", metaErr)
	}
	base := appwire.Thread{}
	if metaErr == nil {
		base.ID = meta.Thread.ID
		base.SessionID = meta.Thread.SessionID
		base.CWD = meta.Thread.CWD
	}
	packed, packErr := packThreadTurnsItemCandidatesWithOptions(candidates, func(response appwire.ThreadTurnsListResponse) (appwire.ThreadTurnsListResponse, error) {
		return response, nil
	}, packItemCandidatesOptions{
		requestedLimit: itemLimit,
		itemsView:      itemsView,
		canonicalizeCandidates: func(window []appitempaging.TranscriptItemCandidate) ([]appitempaging.TranscriptItemCandidate, error) {
			// Image handling is independent of the optional metadata read. A
			// remote source's root-relative routes are neutralized whether or
			// not that read succeeded. The two local passes need the session id
			// and CWD it would have supplied.
			return canonicalizeTranscriptItemCandidatesWith(base, window, func(thread appwire.Thread) appwire.Thread {
				switch {
				case !threadImagesLocal(source):
					return stripRemoteImageRoutes(thread)
				case metaErr == nil:
					return enrichLocalSourcedThreadImages(thread)
				}
				return thread
			})
		},
	})
	if packErr != nil {
		return appwire.ThreadTurnsListResponse{}, true, packErr
	}
	if appwire.HistoryServingFactsRequested(ctx) {
		facts := candidates.History.ServingFacts
		if facts == nil {
			facts = &appwire.HistoryServingFacts{ServingFactsUnavailableReason: "older-source"}
		}
		if source.ID() == appwire.LocalSourceID && facts.ServedFrom == "" {
			factsCopy := *facts
			facts = &factsCopy
			facts.ServedFrom = "live-daemon"
			facts.AsOf = time.Now().UTC().Format(time.RFC3339Nano)
		}
		candidates.History.ServingFacts = facts
	}
	return candidates.History.StampPage(packed), true, nil
}

func blockedUnknownMutationError(clientMutationID string, err error) error {
	if isDaemonRestartRequiredError(err) || isSessionRecoveryAdmissionError(err) {
		return blockedAdmissionMutationError(err, clientMutationID)
	}
	return appwire.MutationUnknown(clientMutationID, err.Error())
}

// unservedMutationError reports a mutation that no daemon took: none served its
// session, and err says why none could be started or reached. Nothing is
// unknown about it, and the cause can pass without anyone acting, so the caller
// keeps the message as unsent and offers it again.
func unservedMutationError(clientMutationID string, err error) error {
	refusal, _ := appwire.SessionUnavailable(err.Error()).WithMutation(clientMutationID, appwire.MutationOutcomeNotAccepted, appwire.RetryDispositionAutomatic)
	return refusal
}

// resumeMayRecover reports whether a resume that failed with err can succeed
// later by itself. A deleted target stays deleted, and a recovery or restart
// fence waits for a person.
func resumeMayRecover(err error) bool {
	return !isTargetDeletedError(err) && !isDaemonRestartRequiredError(err) && !isSessionRecoveryAdmissionError(err)
}

// mutationResumeFailureError reports a resume failure the way the mutation that
// needed the resume must see it.
//
// A resume that failed because the CALLER'S TARGET was deleted is not an unknown
// outcome: that target is gone, and the deletion is this caller's to reconcile,
// so the refusal keeps its own meaning (MutationOutcomeTargetDeleted /
// RetryDispositionNone) and is named for this caller. Without that, a mutation
// whose target was deleted between the failed attempt and the auto-resume would
// come back unknown/blocked and its record would be retained rather than
// reconciled as orphaned.
//
// A resume fences TWO sets, however, and only the first is this caller's target.
// resumeThreadLockedLaunch fences the requested target alone and then every alias
// of its ownership group (deletionFenceErrorForGroup), and it reports the first
// alias it finds deleted. Since the requested target's own fence runs first, a
// group-fence failure the mutation sees is by construction about a SIBLING alias
// -- another name of the session, not the target the caller addressed (see
// deletionFenceErrorForGroup's doc and the force-stop path's identical
// sibling-alias fence). Settling the caller's record as orphaned on a sibling's
// deletion would discard a mutation addressed to a target that may still exist.
//
// The decision therefore asks the fence every admission path already asks --
// deletionFenceError, the single-target fence, which answers for the requested
// target and names the caller's own id -- instead of trusting whichever alias the
// resume reported. When it answers, that refusal is returned (the deletion, named
// for this caller, with its own outcome); when it does not, the failure keeps the
// blocked-unknown envelope.
//
// A resume that failed for any reason that can pass leaves the mutation not
// accepted. A mutation asks for a resume only after its own attempt ended before
// a daemon took it: no source, no daemon to reach, or a daemon that refused it
// because it was retiring. A response lost after the request went out is
// mutationOutcomeUnknown, which asks for no resume.
func mutationResumeFailureError(cfg hubcore.WebConfig, ref, threadID, clientMutationID string, resumeErr error) error {
	if clientMutationID == "" {
		return resumeErr
	}
	if isTargetDeletedError(resumeErr) {
		if own := deletionFenceError(cfg, ref, threadID, clientMutationID); own != nil {
			return own
		}
		// A stable alias can resolve to a different CURRENT target, and the resume
		// fences that resolved ownership too (resumeThread resolves it and hands the
		// resolved target to the locked launch's fence), so a deletion of the target
		// this caller's alias resolves to is the caller's own even though the alias
		// itself is not the deleted record. The resume discards the resolved target
		// when it fails, so re-resolve it with the same resolver instead of
		// guessing. Only these two ends of the caller's own request are claimed, so a
		// SIBLING alias's deletion stays out of this caller's record.
		if resolved := resolvedOwnershipTarget(cfg, ref, threadID); resolved != "" {
			if own := deletionFenceError(cfg, "", resolved, clientMutationID); own != nil {
				return own
			}
		}
	}
	if resumeMayRecover(resumeErr) {
		return unservedMutationError(clientMutationID, resumeErr)
	}
	return blockedUnknownMutationError(clientMutationID, resumeErr)
}

// resolvedOwnershipTarget returns the current target a mutation's ref resolves
// to, computed with the same resolver the resume used (resumeOwnership), or ""
// when it cannot be resolved: the hub holds no resume authority to resolve with,
// the ref is not a local one, the request names no id, or the ownership chain
// refuses to resolve (a pending recovery obligation, a cycle).
//
// It mirrors resumeThread's own derivation of the requested identity, so the
// chain walked here is the chain that resume walked; a resolution that has moved
// on since the resume failed simply yields a target the fence does not recognize,
// which keeps the caller's record retained rather than misattributed.
func resolvedOwnershipTarget(cfg hubcore.WebConfig, ref, threadID string) string {
	if cfg.ResumeLocks == nil {
		return ""
	}
	parsed, err := appwire.ParseRef(ref)
	if err != nil || parsed.SourceID != appwire.LocalSourceID {
		return ""
	}
	requestedID := strings.TrimSpace(threadID)
	if requestedID == "" {
		requestedID = parsed.ThreadID
	}
	if requestedID == "" {
		return ""
	}
	target, _, err := resumeOwnership(cfg, requestedID, parsed.ThreadID)
	if err != nil {
		return ""
	}
	return target
}

// canonicalMutationID returns the form two clientMutationId values are compared
// in.
//
// The hub does not trim the caller's id: it echoes exactly what the caller sent,
// because every client correlates its outbox record by that id. The daemon does
// trim it, at its own handler boundary, before a receipt or a refusal ever names
// it (server/appwire_turn_handlers.go's handleAppTurn* and appwire_thread_clear.go's handleAppThreadClear set
// params.ClientMutationID = strings.TrimSpace(params.ClientMutationID), and
// agent/session_notes_mutations.go does the same). A byte-exact hub comparison would
// therefore fail to see a padded caller id (" mut-1 ") in the normalized id the
// daemon named ("mut-1"), and treat a known rejection or deletion as if it
// belonged to someone else.
func canonicalMutationID(id string) string { return strings.TrimSpace(id) }

// mutationIDsMatch reports whether a caller's clientMutationId and the id a
// hub-visible error names refer to the same mutation, compared canonically (see
// canonicalMutationID). Only a non-empty error id can match: an error that names
// no mutation never names the caller's.
func mutationIDsMatch(callerID, errorID string) bool {
	canonical := canonicalMutationID(errorID)
	return canonical != "" && canonical == canonicalMutationID(callerID)
}

// errorNamesClientMutation reports whether err already carries clientMutationID,
// the id of the mutation the caller submitted.
//
// Every client judges a failed mutation by that id alone: the web outbox's
// dispatcher refuses to correlate a failure that names none and a different id
// (appwire-client/typescript/state/mutation/dispatcher.ts), so the record stays
// "submitting" -- the prompt is neither delivered nor surfaced as failed, and
// the user has to retype it. A refusal the daemon minted for the caller's own
// mutation (rejectClientMutation sets the id) needs no help; a refusal that
// names a different mutation is no more correlatable for this caller than one
// that names none, and one that names none has to be wrapped before it leaves
// the hub.
//
// The comparison is canonical, not byte-exact (see mutationIDsMatch): the hub
// does not trim the caller's id, but the daemon names the id it trimmed, so a
// padded caller id would otherwise fail to recognize its own rejection. This is
// a comparison-time canonicalization only -- an id the hub echoes back stays
// exactly what the caller sent (see adoptCallerMutationID), because the client
// correlates byte-for-byte.
//
// The wire client decodes ErrorData as a map on some paths and as the typed
// struct on others, so both shapes are read -- the same convention
// app_retirement_resume.go's isLifecycleRetiringError follows.
func errorNamesClientMutation(err error, clientMutationID string) bool {
	if clientMutationID == "" {
		return false
	}
	wire, ok := wireErrorFromError(err)
	if !ok {
		return false
	}
	return mutationIDsMatch(clientMutationID, clientMutationIDFromData(wire.Data))
}

// adoptCallerMutationID hands err back with its clientMutationId rewritten to
// the caller's own id when the error names the same mutation in canonical form
// but not byte-for-byte -- the daemon trims the id before naming it, the caller
// submitted it padded.
//
// The rewrite is what keeps the response echoable: every client correlates its
// outbox record byte-for-byte against the id it submitted
// (appwire-client/typescript/state/mutation/dispatcher.ts compares
// data.clientMutationId !== record.clientMutationId), so a response carrying the
// daemon's normalized id would never settle a record that submitted a padded
// one. The id is never rewritten to a trimmed form -- the caller's own id is
// always the one echoed.
//
// err is returned unchanged when there is nothing to rewrite: it is not a
// WireError, it names no id, it already names the caller's id, or it names a
// mutation that is not the caller's. The rewrite handles both decoded shapes
// (typed ErrorData and map[string]any) through WireError.WithMutation, as
// nameTargetDeletedFailure does.
func adoptCallerMutationID(err error, clientMutationID string) error {
	if clientMutationID == "" {
		return err
	}
	wire, ok := wireErrorFromError(err)
	if !ok || wire.Data == nil {
		return err
	}
	named := clientMutationIDFromData(wire.Data)
	if named == clientMutationID || !mutationIDsMatch(clientMutationID, named) {
		return err
	}
	wire, ok = wire.WithMutation(clientMutationID, "", "")
	if !ok {
		return err
	}
	return wire
}

// adoptCallerMutationReceipt returns receipt with its ClientMutationID rewritten
// to the caller's own id when the receipt names the same mutation in canonical
// form but not byte-for-byte -- the daemon trims the id before it mints the
// receipt, while the caller submitted it padded.
//
// A successful mutation's receipt is what settles the caller's outbox record,
// and every client correlates that record byte-for-byte against the id it
// submitted (appwire-client/typescript/state/mutation/dispatcher.ts compares
// receipt.clientMutationId !== record.clientMutationId). A receipt naming the
// daemon's normalized id would therefore leave a padded record submitting even
// though the mutation applied: the success-path twin of the failure-path
// rewrite adoptCallerMutationID performs. Only the id changes -- disposition,
// thread/instance/turn ids, queue entry ids and projection state are untouched
// -- and the id is never rewritten to a trimmed form.
func adoptCallerMutationReceipt(receipt appwire.MutationReceipt, clientMutationID string) appwire.MutationReceipt {
	if clientMutationID == "" || receipt.ClientMutationID == clientMutationID {
		return receipt
	}
	if !mutationIDsMatch(clientMutationID, receipt.ClientMutationID) {
		return receipt
	}
	receipt.ClientMutationID = clientMutationID
	return receipt
}

// adoptFailureClientMutationID adopts the caller's own id onto a failure a
// direct mutation path returned: first nameTargetDeletedFailure's stamp for an
// ID-LESS target deletion, then adoptCallerMutationID's canonical rewrite.
//
// A target deletion is one failure the hub can always attribute to the
// caller whose mutation hit it, even when the error says nothing about which
// mutation that was: a preflight thread/read deletion relayed from a remote hub
// reaches the hub with no clientMutationId at all (app_relay.go's startTurn
// hands it back untouched when the hub holds no deletion record of its own), and
// the deleting client's record is the caller's. Stamping the caller's id keeps
// the deletion's own outcome (targetDeleted / none) so the client reconciles the
// record as orphaned instead of leaving it submitting. nameTargetDeletedFailure
// is reused exactly as the retry path uses it -- it already refuses to touch a
// deletion that names a different mutation.
//
// A mutation this hub never forwarded to the session's remote hub is the other:
// the refusal is about this request, and nothing was sent. It is named as not
// accepted and safe to retry, or the client would keep the attempt as one that
// may have arrived.
//
// Nothing else acquires an id here. An error that already names a DIFFERENT
// mutation is not this caller's to own (adoptCallerMutationID leaves it, and
// nameTargetDeletedFailure declines it), and any other ID-LESS error could
// belong to any caller, so it is left exactly as it is rather than claimed for
// this one.
func adoptFailureClientMutationID(err error, clientMutationID string) error {
	if err == nil || clientMutationID == "" {
		return err
	}
	if isTargetDeletedError(err) {
		if enriched := nameTargetDeletedFailure(clientMutationID, err); enriched != nil {
			return enriched
		}
	}
	if refusal, ok := appsource.MutationNeverForwarded(err); ok {
		refusal, _ = refusal.WithMutation(clientMutationID, appwire.MutationOutcomeNotAccepted, appwire.RetryDispositionAutomatic)
		return refusal
	}
	return adoptCallerMutationID(err, clientMutationID)
}

// refusedBeforeSend names clientMutationID as not accepted by err, a failure
// the hub met before it sent the mutation to a daemon. Only the place that
// knows nothing was sent may call it: a daemon can answer with the same code
// and text.
//
// A few failures keep their own answer. A read that failed decided nothing (see
// uncheckedError); a session without a daemon is what a resume is for; a
// deleted target, a recovery or restart fence and a refused request shape each
// tell the client more; and the caller's own cancellation is no mutation
// outcome.
func refusedBeforeSend(clientMutationID string, err error) error {
	if _, unchecked := errors.AsType[uncheckedError](err); unchecked ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		isSessionUnavailableError(err) || !resumeMayRecover(err) || isShapeRefusal(err) {
		return unsentError{error: err, cause: err}
	}
	return unsentError{error: causedWireError{wire: appserver.WireError(err).NotAccepted(clientMutationID), cause: err}, cause: err}
}

// unsentError is the answer to an attempt that failed before it sent the
// mutation. cause is the failure without what the answer says of the mutation.
type unsentError struct {
	error
	cause error
}

func (e unsentError) Unwrap() error { return e.error }

// provesUnsent reports whether the failure of an attempt proves that no daemon
// got the mutation.
func provesUnsent(err error) bool {
	if _, unsent := errors.AsType[unsentError](err); unsent {
		return true
	}
	if _, unchecked := errors.AsType[uncheckedError](err); unchecked {
		return true
	}
	if _, unforwarded := appsource.MutationNeverForwarded(err); unforwarded {
		return true
	}
	data, _ := typedWireErrorData(err)
	return data.MutationOutcome == appwire.MutationOutcomeNotAccepted
}

// retryFailure is the failure of a retry as it counts for the whole request.
// Without proof that the attempt before it sent nothing, that attempt may have
// been carried out and lost its answer, so a retry that failed before its own
// send settles nothing, and only its bare cause is left.
func retryFailure(firstUnsent bool, err error) error {
	if firstUnsent {
		return err
	}
	if unsent, ok := errors.AsType[unsentError](err); ok {
		err = unsent.cause
	}
	if unchecked, ok := errors.AsType[uncheckedError](err); ok {
		err = unchecked.error
	}
	return err
}

// uncheckedError is the failure of a read that a check before the send needed.
// The check could not be made, which says nothing for or against the request.
type uncheckedError struct{ error }

func (e uncheckedError) Unwrap() error { return e.error }

// refusesRead reports whether a read failed with an answer that asking again
// would only repeat: the request, its method or its target is refused.
func refusesRead(err error) bool {
	wire := appserver.WireError(err)
	return wire.Code == appwire.CodeInvalidParams || wire.Code == appwire.CodeInvalidRequest || wire.Code == appwire.CodeMethodNotFound
}

// requireClientMutationID refuses a mutation request that carries no
// clientMutationId, which every receipt-bearing mutation correlates on.
func requireClientMutationID(clientMutationID string) error {
	if strings.TrimSpace(clientMutationID) == "" {
		return appwire.InvalidParams("clientMutationId is required")
	}
	return nil
}

// relayOwnedMutation resolves the source owning ref and runs call against it
// under the deletion-target ownership of the caller's mutation.
func relayOwnedMutation[R any](ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, ref, threadID, clientMutationID string, call func(appsource.Source) (R, error)) (R, error) {
	return withDeletionTargetOwnership(ctx, cfg, ref, threadID, clientMutationID, func() (R, error) {
		source, err := sourceForThread(sources, ref, threadID)
		if err != nil {
			var zero R
			return zero, err
		}
		return call(source)
	})
}

// adoptCallerMutationResult adopts the caller's ID onto a successful receipt
// or a failed result. receipt points to the handler's local response field.
// Failed results leave that field unchanged. The daemon's durable ID and the
// result's other fields retain their original meaning.
func adoptCallerMutationResult(receipt *appwire.MutationReceipt, err error, clientMutationID string) error {
	if err != nil {
		return adoptFailureClientMutationID(err, clientMutationID)
	}
	*receipt = adoptCallerMutationReceipt(*receipt, clientMutationID)
	return nil
}

// isShapeRefusal reports whether err refuses the request's shape: appwire's
// invalid-params and invalid-request codes carrying the invalidParams
// discriminant, decided before anything executes.
//
// The code alone is not enough. CodeInvalidParams is shared with
// resourceNotFound, transcriptItemCursorStale, and invalidHostField, which mean
// something entirely different to the caller; matching the code alone would let
// any of them masquerade as a deterministic shape refusal. Requiring the
// discriminant is what separates a true shape refusal -- resending the identical
// payload can never answer differently, and the web outbox already recovers from
// an uncorrelated one, so wrapping it as an unknown mutation outcome would tell
// the caller less than the refusal itself does -- from those other refusals.
func isShapeRefusal(err error) bool {
	wire, ok := wireErrorFromError(err)
	if !ok || wire.Data == nil {
		return false
	}
	if wire.Code != appwire.CodeInvalidParams && wire.Code != appwire.CodeInvalidRequest {
		return false
	}
	return evenerErrorInfoFromData(wire.Data) == string(appwire.ErrorInvalidParams)
}

// namesOtherMutation reports whether a refusal names a clientMutationId that
// belongs to a caller other than this one: a non-empty id that is not the
// caller's. The client dispatcher correlates by that id alone, so such a refusal
// is unrelated to this caller's record and must not be returned as its own.
//
// The comparison is canonical, like errorNamesClientMutation's: the daemon names
// the trimmed id while the hub holds the caller's verbatim one, so a padded
// caller id must still recognize its own refusal rather than have it
// treated as another caller's.
func namesOtherMutation(err error, clientMutationID string) bool {
	wire, ok := wireErrorFromError(err)
	if !ok || wire.Data == nil {
		return false
	}
	id := clientMutationIDFromData(wire.Data)
	canonical := canonicalMutationID(id)
	return canonical != "" && canonical != canonicalMutationID(clientMutationID)
}

// correlateRetryFailure decides what a retry that an earlier failure's resume
// made possible must report when it fails in turn.
//
// Several failures keep their own meaning and are returned unchanged: the
// caller's own cancellation (context.Canceled / context.DeadlineExceeded, which
// is not a mutation outcome at all), a refusal that already names this caller's
// mutation, and a true shape refusal (see isShapeRefusal) that is this caller's
// to own -- one that names NO mutation id or names the caller's own. A shape
// refusal that names a DIFFERENT mutation belongs to that other caller: it is
// not passed through, because the client would treat it as unrelated to its
// record and skip the no-id recovery path it applies to invalid-params, leaving
// this caller's mutation stuck submitting. The one exemption whose meaning is
// kept but whose id is added is a target deletion that names no mutation
// (below). Everything else is a failure no client's mutation dispatcher can
// classify -- one that names no clientMutationId, or names a different mutation
// (the web outbox correlates by that id alone) -- and is wrapped in the
// blocked-unknown envelope so the mutation is retained for a retry rather than
// left submitting forever (see blockedUnknownMutationError).
//
// A retry that again found no daemon was not accepted, like the attempt before
// it, and is reported that way (see unservedMutationError).
//
// The one exemption that is enriched rather than returned unchanged is a target
// deletion that names no mutation: it is handed back with this caller's
// clientMutationId stamped on it (keeping MutationOutcomeTargetDeleted) so the
// dispatcher can settle it as orphaned rather than be left unable to classify
// it. A deletion that names a DIFFERENT mutation is not this caller's to settle,
// so it is blocked-unknown instead. See nameTargetDeletedFailure.
//
// A nil return means err keeps its own meaning; callers return err unchanged.
// Shared by turn/start's retryAfterResume and withSessionResume's post-resume
// retry so every resume-once-then-retry mutation correlates its retry failure
// the same way.
func correlateRetryFailure(clientMutationID string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil
	}
	if isSessionUnavailableError(err) && !namesOtherMutation(err, clientMutationID) {
		return unservedMutationError(clientMutationID, err)
	}
	if errorNamesClientMutation(err, clientMutationID) {
		return nil
	}
	// A shape refusal is preserved only when it is this caller's to own: one that
	// names no mutation, or names the caller's own (returned above). A refusal
	// naming a DIFFERENT mutation is not this caller's to act on, and passing it
	// through unchanged would leave this caller's record submitting, so it falls
	// through to the blocked-unknown default below.
	if isShapeRefusal(err) && !namesOtherMutation(err, clientMutationID) {
		return nil
	}
	if isTargetDeletedError(err) {
		// A target deletion is the caller's to settle only when it names this
		// caller's mutation (returned unchanged above) or names none at all. A
		// deletion that names none -- e.g. a preflight thread/read deletion
		// relayed from a remote hub -- leaves the dispatcher unable to
		// correlate the record, so it is stamped with this caller's id rather
		// than hidden behind a generic outage. A deletion naming a DIFFERENT
		// mutation is not this caller's to settle: restamping it would make
		// that other caller's record settle as orphaned, so it falls through to
		// the blocked-unknown default below, retaining this caller's record.
		if clientMutationID == "" {
			return nil
		}
		if enriched := nameTargetDeletedFailure(clientMutationID, err); enriched != nil {
			return enriched
		}
	}
	// Nothing was sent when the read before it failed. The client offers the
	// request again, unless the read would only get the same refusal.
	if unchecked, ok := errors.AsType[uncheckedError](err); ok && resumeMayRecover(err) {
		if refusesRead(err) {
			return refusedBeforeSend(clientMutationID, unchecked.error)
		}
		return unservedMutationError(clientMutationID, err)
	}
	return blockedUnknownMutationError(clientMutationID, err)
}

// nameTargetDeletedFailure enriches a target-deletion refusal with the caller's
// mutation id when it names NO mutation at all, keeping the deletion's own
// outcome (MutationOutcomeTargetDeleted / RetryDispositionNone). A deletion
// that already names the caller's own mutation needs no help; a deletion that
// names a DIFFERENT mutation is not this caller's to restamp -- doing so would
// let this caller's dispatcher settle the other mutation as orphaned -- so it
// is left to correlateRetryFailure's blocked-unknown default.
//
// A nil return means the refusal already names this caller's mutation (or
// names a different one, or carries no WireError to enrich), so the caller
// returns it unchanged (or falls through to blocked-unknown). A non-nil return
// is the refusal with clientMutationId set, which the caller returns in its
// place.
func nameTargetDeletedFailure(clientMutationID string, err error) error {
	if clientMutationID == "" || errorNamesClientMutation(err, clientMutationID) {
		return nil
	}
	wire, ok := wireErrorFromError(err)
	if !ok {
		return nil
	}
	// Only a deletion that names NO mutation is enriched. One that names a
	// different mutation belongs to that other caller and must not be restamped
	// as this caller's, or this caller's dispatcher would settle the other
	// mutation as orphaned.
	if clientMutationIDFromData(wire.Data) != "" {
		return nil
	}
	// The wire client decodes Data as the typed appwire.ErrorData on some paths
	// and as map[string]any on others; both are stamped the same way
	// blockedAdmissionMutationError stamps its own, without disturbing the
	// deletion outcome the refusal already carries.
	wire, ok = wire.WithMutation(clientMutationID, "", "")
	if !ok {
		return nil
	}
	return wire
}

// allowsPastFallbackAfterLiveReadFailure preserves atomic rejoin once a live
// relay is available. A subscribed local read with no rendezvous entry never
// acquired a relay, so it may still hydrate the persisted transcript.
func allowsPastFallbackAfterLiveReadFailure(source appsource.Source, params appwire.ThreadReadParams, err error) bool {
	// A peer refusing the outline view is alive and negotiating, not gone. Its
	// saved transcript would be older history than the live full-view pages
	// the caller should page instead.
	if appwire.IsOutlineUnsupported(err) {
		return false
	}
	if params.LiveOnly {
		return false
	}
	if !params.Subscribe {
		return true
	}
	_, requiresLiveHandoff := source.(appsource.RelaySessionSource)
	return !requiresLiveHandoff || isDeadSessionError(err)
}

// hubLaunchConfigRoot resolves cfg.LaunchConfigRoot, falling back to
// userdirs.DefaultConfigRoot() when unset (a zero-value WebConfig built
// directly, as some tests do), and returns "" when no root resolves. An empty
// result means "no user config root": launchconfig then applies no user-level
// layers.
func hubLaunchConfigRoot(cfg hubcore.WebConfig) string {
	if cfg.NoLaunchConfigUserLayer {
		// An explicitly empty root applies no user-level layer; do not fall
		// back to the default root and read a launch.toml the spawned worker
		// never applies.
		return ""
	}
	root := cfg.LaunchConfigRoot
	if root == "" {
		root = userdirs.DefaultConfigRoot()
	}
	return root
}

// hubAuthStateRoot is where the auth controller keeps OAuth records: the
// registry's state root, because registry credential resolution reads
// auth/<instance>.json from there. The hub loads its registry at
// userdirs.DefaultStateRoot() whatever hub_state_root says, so a record kept
// under HubStateRoot would be a login the registry, the credential probe and
// every spawned child never see. Before the first successful load the registry
// cannot name its root; the answer stays empty and the auth controller
// resolves that same default itself.
//
// With no registry wired at all (a bare test config), there is no registry
// root to defer to: the config's own HubStateRoot owns the auth records and
// the endpoint-fingerprint key. Without it, every such server in the process
// would share the process-wide XDG key.
func hubAuthStateRoot(cfg hubcore.WebConfig) string {
	if cfg.Registry == nil {
		return strings.TrimSpace(cfg.HubStateRoot)
	}
	if r := cfg.Registry.Get(); r != nil {
		return r.StateRoot()
	}
	return ""
}

// hubLogFor is where the hub's operational log lines go: cfg.Log, or
// stderr with the hub component's prefix.
func hubLogFor(cfg hubcore.WebConfig) *slog.Logger {
	if cfg.Log != nil {
		return cfg.Log
	}
	// Resolve the sink once, when the logger is built, not per call. A server
	// goroutine outlives the test that started it, so reading the mutable
	// os.Stderr global from it races any test that redirects os.Stderr
	// (captureHubStderr, issue #2783). The startup path sets the sink before
	// any server runs, so this captures the same destination it always wanted.
	return componentlog.New("hub")
}

// hubLogfFunc adapts a slog logger to the appserver's printf-style sink. The
// appserver API predates componentlog and is shared with non-hub embedders, so
// the hub converts at the boundary instead of changing that API.
func hubLogfFunc(log *slog.Logger) func(format string, args ...any) {
	return func(format string, args ...any) {
		log.Info(fmt.Sprintf(format, args...))
	}
}

// navigationStatsLogFor is where navigation build stats lines go. Tests that
// build a hub web server replace it so a slow build cannot write to stderr
// outside a test that asserts the line (which passes cfg.Log).
var navigationStatsLogFor = hubLogFor

// concurrentForwardedRequest is the ConcurrentRequest policy newHubAppServer
// installs: requests whose cost can stall on a remote party, daemon wait, or
// local filesystem walk/stat leave the connection's serial worker so they never
// head-of-line block the browser's socket. forwardedHostRead admits a proxied
// host read; forwardedFilesSearch admits order-free read-only evener/files/search
// across remote refs (per-host pool), local refs, and explicit cwds (local
// pool); forwardedThreadMetadataRead admits non-subscribing metadata previews
// per ref host so a stalled peer fills only its own pool and fails fast with
// Unavailable; forwardedDaemonControl admits a daemon retire forwarded to the
// local daemon (#4080, #3921); forwardedProvisionPlan admits a plan whose
// remote inventory reply can stall; forwardedMCPOverview admits the bare MCP
// overview probe into the local pool; a connected hub's peer request reads git
// or resumes a session, so it leaves the bridge's worker too. Each predicate
// keeps malformed or invalid params inline so error order stays deterministic.
func concurrentForwardedRequest(method string, params json.RawMessage) (pool string, ok bool) {
	if pool, ok := forwardedHostRead(method, params); ok {
		return pool, true
	}
	if pool, ok := forwardedFilesSearch(method, params); ok {
		return pool, true
	}
	if pool, ok := forwardedHarnessOptions(method, params); ok {
		return pool, true
	}
	if pool, ok := forwardedMCPOverview(method, params); ok {
		return pool, true
	}
	if pool, ok := forwardedMutationStatus(method, params); ok {
		return pool, true
	}
	if pool, ok := forwardedProvisionPlan(method, params); ok {
		return pool, true
	}
	if pool, ok := forwardedThreadMetadataRead(method, params); ok {
		return pool, true
	}
	if method == appwire.MethodHubSessionToolsPeer {
		return appwire.LocalSourceID, true
	}
	return forwardedDaemonControl(method, params)
}

// forwardedProvisionPlan admits a provisioning plan for a named host into that
// host's pool: its cost is the remote inventory reply, which must not
// serialize behind the browser's other requests. Malformed or host-less
// params stay inline so validation error ordering stays deterministic.
func forwardedProvisionPlan(method string, params json.RawMessage) (string, bool) {
	if method != appwire.MethodEvenerHostProvisionPlan {
		return "", false
	}
	var plan appwire.HostProvisionPlanParams
	if json.Unmarshal(params, &plan) != nil {
		return "", false
	}
	host := strings.TrimSpace(plan.Name)
	if host == "" {
		return "", false
	}
	return host, true
}

// forwardedMutationStatus admits a reconnect status query into its target's
// per-host pool: settlement reads must not serialize behind an upload forwarding
// over the same host's connection.
func forwardedMutationStatus(method string, params json.RawMessage) (string, bool) {
	if method != appwire.MethodEvenerMutationStatus {
		return "", false
	}
	var status appwire.MutationStatusParams
	if json.Unmarshal(params, &status) != nil {
		return "", false
	}
	ref := strings.TrimSpace(status.Ref)
	if ref == "" {
		return appwire.LocalSourceID, true
	}
	parsed, err := appwire.ParseRef(ref)
	if err != nil || parsed.SourceID == "" {
		return "", false
	}
	return parsed.SourceID, true
}

func forwardedThreadMetadataRead(method string, params json.RawMessage) (string, bool) {
	if method != appwire.MethodEvenerThreadMetadataRead {
		return "", false
	}
	var readParams appwire.ThreadMetadataReadParams
	if json.Unmarshal(params, &readParams) != nil {
		return "", false
	}
	parsed, err := appwire.ParseRef(strings.TrimSpace(readParams.Ref))
	if err != nil || parsed.SourceID == "" {
		return "", false
	}
	return parsed.SourceID, true
}

func forwardedFilesSearch(method string, params json.RawMessage) (string, bool) {
	if method != appwire.MethodEvenerFilesSearch {
		return "", false
	}
	var searchParams appwire.FilesSearchParams
	if json.Unmarshal(params, &searchParams) != nil {
		return "", false
	}
	ref := strings.TrimSpace(searchParams.Ref)
	cwd := strings.TrimSpace(searchParams.CWD)
	if (ref == "" && cwd == "") || (ref != "" && cwd != "") {
		return "", false
	}
	if cwd != "" {
		return appwire.LocalSourceID, true
	}
	parsed, err := appwire.ParseRef(ref)
	if err != nil || parsed.SourceID == "" {
		return "", false
	}
	return parsed.SourceID, true
}

// forwardedHarnessOptions admits direct ACP harness option discovery into the
// local concurrent pool so an uncached probe cannot block thread/start or other
// ordered requests on the browser connection's serial worker. Malformed or
// native-harness params stay inline so validation error ordering is unchanged.
func forwardedHarnessOptions(method string, params json.RawMessage) (string, bool) {
	if method != appwire.MethodEvenerHarnessOptions {
		return "", false
	}
	var opts appwire.HarnessOptionsParams
	if json.Unmarshal(params, &opts) != nil || !foreignHarness(strings.TrimSpace(opts.Harness)) {
		return "", false
	}
	return appwire.LocalSourceID, true
}

// forwardedMCPOverview admits the bare evener/mcp/overview probe into the
// local concurrent pool so a stalled MCP server cannot block unrelated requests
// on the browser connection's serial worker. Malformed params stay inline so
// validation error ordering is unchanged.
func forwardedMCPOverview(method string, params json.RawMessage) (string, bool) {
	if method != appwire.MethodEvenerMCPOverview {
		return "", false
	}
	var overview appwire.MCPOverviewParams
	if len(params) > 0 && json.Unmarshal(params, &overview) != nil {
		return "", false
	}
	return appwire.LocalSourceID, true
}

func newHubAppServer(cfg hubcore.WebConfig, sources *appsource.Registry) *appserver.Server {
	return newHubAppServerWithNavigation(cfg, sources, nil, nil)
}

func newHubAppServerWithNavigation(cfg hubcore.WebConfig, sources *appsource.Registry, navigation *NavigationService, resolve topLevelSessionResolver) *appserver.Server {
	server, _, _, _, _ := newHubAppServerWithNavigationAndTrace(cfg, sources, navigation, resolve, nil)
	return server
}

// newHubAppServerWithNavigationAndTrace builds the RPC server and registers
// every handler. cfg.PluginManager, when set, is the one every plugin
// handler here uses (newWebServer constructs it and wires it, after this
// function returns, to the very server it built, so it wires nothing here);
// nil falls back to a fresh plugins.NewManager(cfg.PluginRoot), wired to this
// server directly, for a caller that never builds through newWebServer
// (most tests, and any embedder calling this constructor's exported
// wrappers directly).
func newHubAppServerWithNavigationAndTrace(cfg hubcore.WebConfig, sources *appsource.Registry, navigation *NavigationService, resolve topLevelSessionResolver, appwireTrace *appserver.WebSocketTrace) (*appserver.Server, *hubHostAdminController, *hubHostManager, *hubNotices, *hubAuthController) {
	server, hostAdmin, hostManage, notices, authController, _, _ := newHubAppServerWithNavigationAndTraceAndSchedules(cfg, sources, navigation, resolve, appwireTrace)
	return server, hostAdmin, hostManage, notices, authController
}

func newHubAppServerWithNavigationAndTraceAndSchedules(cfg hubcore.WebConfig, sources *appsource.Registry, navigation *NavigationService, resolve topLevelSessionResolver, appwireTrace *appserver.WebSocketTrace) (*appserver.Server, *hubHostAdminController, *hubHostManager, *hubNotices, *hubAuthController, *hubSchedules, *hubMCPAuthController) {
	// One fallback registry when cfg carries no live one, built once here so
	// every host surface below — attach, management, and the admin proxy —
	// validates against the same instance: a host added at runtime must be
	// attachable and administrable, never "unknown" to a sibling handler
	// that built its own copy from the configured entries. main.go always
	// threads the live registry; the fallback is the embedder/test shape
	// (newWebServer nil-defaults its own cfg copy the same way).
	if cfg.RemoteHostRegistry == nil {
		cfg.RemoteHostRegistry = hostRegistryFromConfig(cfg)
	}
	if cfg.CreationStore == nil && cfg.CreationStoreErr == nil {
		cfg.CreationStore, cfg.CreationStoreErr = hubcore.NewCreationStore(cfg.HubStateRoot)
	}
	capability := &appwire.NavigationCapability{Version: 1}
	var capabilityProvider func() *appwire.NavigationCapability
	if navigation != nil {
		capability = nil
		capabilityProvider = func() *appwire.NavigationCapability {
			return navigation.Capability()
		}
	}
	hubLog := hubLogFor(cfg)
	server := appserver.NewServer(appserver.ServerConfig{
		ServerName:   "evener-hub",
		Version:      Version,
		BuildVersion: buildinfo.Version(),
		SourceID:     appwire.LocalSourceID,
		HubName:      hubDisplayName(cfg.HubName, cfg.LocalHostName),
		// The hub's own machine: its system and architecture from the running
		// binary, and its project roots from hub.toml's top-level `roots`, so a
		// client showing the hub's own machine beside its SSH hosts has the
		// same facts a HostRow carries.
		OS:                   runtime.GOOS,
		Arch:                 runtime.GOARCH,
		Roots:                cfg.MachineRoots,
		WebSocketTrace:       appwireTrace,
		Navigation:           capability,
		NavigationCapability: capabilityProvider,
		Logf:                 hubLogfFunc(hubLog),
		SpeechTranscriptionAvailable: func() bool {
			_, ok := speechProvider(cfg, cfg.SpeechStore.Snapshot())
			return ok
		},
		ConnectionAdmissionContext: func(ctx context.Context) context.Context {
			return admitSessionConnection(ctx, cfg)
		},
		RequestAdmissionContext: func(ctx context.Context, message appwire.Message) context.Context {
			return admitSessionRecovery(admitConnectionRequest(ctx), cfg, message)
		},
		ConcurrentRequest: concurrentForwardedRequest,
		SubscriptionAdmissionResolver: func(msg appwire.Message) appserver.SubscriptionAdmissionResolution {
			notSubscribe := appserver.SubscriptionAdmissionResolution{Intent: appserver.SubscriptionAdmissionNotSubscribe}
			if msg.Request == nil {
				return notSubscribe
			}
			threadRead := appserver.IsThreadReadMethod(msg.Request.Method)
			if !threadRead && msg.Request.Method != appwire.MethodThreadUnsubscribe {
				return notSubscribe
			}
			var params appwire.ThreadReadParams
			if msg.Request.Method == appwire.MethodThreadUnsubscribe {
				var unsubscribe appwire.ThreadUnsubscribeParams
				if json.Unmarshal(msg.Request.Params, &unsubscribe) != nil {
					return appserver.SubscriptionAdmissionResolution{Intent: appserver.SubscriptionAdmissionInvalid}
				}
				params.Ref, params.ThreadID = unsubscribe.Ref, unsubscribe.ThreadID
			} else if json.Unmarshal(msg.Request.Params, &params) != nil {
				return appserver.SubscriptionAdmissionResolution{Intent: appserver.SubscriptionAdmissionInvalid}
			}
			// A durably deleted target has no source left to resolve. Let the
			// read handler return its terminal fence instead of replacing it
			// with retryable unresolved admission. No subscription can open.
			if threadRead && deletionFenceError(cfg, params.Ref, params.ThreadID, "") != nil {
				return notSubscribe
			}
			source, err := sourceForThread(sources, params.Ref, params.ThreadID)
			if err != nil {
				if _, parseErr := appwire.ParseRef(strings.TrimSpace(params.Ref)); params.Ref != "" && parseErr != nil {
					return appserver.SubscriptionAdmissionResolution{Intent: appserver.SubscriptionAdmissionInvalid}
				}
				if threadRead && params.Subscribe {
					if past, ok := pastEntryForRead(cfg, params); ok && past.Row().ID != "" {
						return appserver.SubscriptionAdmissionResolution{Key: normalizedAdmissionRef(params), Intent: appserver.SubscriptionAdmissionResolved}
					}
				}
				return appserver.SubscriptionAdmissionResolution{Intent: appserver.SubscriptionAdmissionUnresolved}
			}
			if threadRead && !params.Subscribe &&
				(params.AnswerContinuation != nil || !sourceSupportsThreadRelay(source) || !relayOnThreadRead(source)) {
				return notSubscribe
			}
			// Stable refs and current IDs name one pending admission, but
			// must not rewrite the relay's notification delivery identity.
			if daemon, ok := source.(*appsource.LocalDaemonSource); ok {
				ref, err := daemon.ResolveSubscriptionAdmission(params)
				if err != nil && threadRead && params.Subscribe {
					if past, pastOK := pastEntryForRead(cfg, params); pastOK && past.Row().ID != "" {
						return appserver.SubscriptionAdmissionResolution{Key: normalizedAdmissionRef(params), Intent: appserver.SubscriptionAdmissionResolved}
					}
					if cfg.Roster != nil {
						if key, ok := cfg.Roster.RestartRequiredRootRef(normalizedAdmissionRef(params)); ok {
							return appserver.SubscriptionAdmissionResolution{Key: key, Intent: appserver.SubscriptionAdmissionResolved}
						}
					}
				}
				if err != nil {
					if msg.Request.Method == appwire.MethodThreadUnsubscribe {
						delivery := normalizedAdmissionRef(params)
						if source != nil {
							if resolvedDelivery, _, deliveryErr := threadRelayTarget(source, params); deliveryErr == nil {
								delivery = resolvedDelivery
							}
						}
						if delivery != "" {
							return appserver.SubscriptionAdmissionResolution{Key: delivery, SecondaryKey: normalizedAdmissionRef(params), Intent: appserver.SubscriptionAdmissionUnresolved}
						}
					}
					return appserver.SubscriptionAdmissionResolution{Intent: appserver.SubscriptionAdmissionUnresolved}
				}
				if delivery, _, deliveryErr := threadRelayTarget(source, params); deliveryErr == nil {
					return appserver.SubscriptionAdmissionResolution{Key: ref.String(), SecondaryKey: delivery, Intent: appserver.SubscriptionAdmissionResolved}
				}
				return appserver.SubscriptionAdmissionResolution{Key: ref.String(), Intent: appserver.SubscriptionAdmissionResolved}
			}
			// A federated source is keyed by the ref it was addressed with
			// (relayDeliveryTarget), so a read carrying both the stable ref and
			// the thread's current ID admits under the identity a ref-only
			// thread/unsubscribe resolves.
			key, _, err := relayDeliveryTarget(source, params)
			if err != nil {
				return appserver.SubscriptionAdmissionResolution{Intent: appserver.SubscriptionAdmissionInvalid}
			}
			return appserver.SubscriptionAdmissionResolution{Key: key, Intent: appserver.SubscriptionAdmissionResolved}
		},
		Features: appwire.FeatureSet{
			SessionTools:               cfg.HubID != "",
			Voice:                      true,
			VoiceArmV1:                 true,
			VoicePresentationContextV1: true,
			ThreadList:                 true,
			ThreadTurnsList:            true,
			TurnStart:                  true,
			TurnSteer:                  true,
			ThreadClear:                true,
			ThreadShutdown:             true,
			ForkFromTurn:               true,
			Tasks:                      true,
			TranscriptList:             true,
			ModelList:                  true,
			DirectoryComplete:          true,
			Auth:                       true,
			TranscriptDisplaySettings:  true,
			KeybindingsSettings:        true,
			ThreadStartIdempotency:     cfg.CreationIdempotencyAvailable(),
			ThreadForkIdempotency:      cfg.CreationIdempotencyAvailable(),
			FileInput:                  true,
			MutationStatusV1:           true,
			HistoryOutlineV1:           true,
			HostProvisionV1:            cfg.Registry != nil,
			NavigationProjectSort:      true,
		},
	})
	// One credentials store for every credential surface this server builds.
	// One store for every credential surface, resolved once by the auth
	// controller's constructor (hubCredentialStore) and read back below: each
	// surface resolving the fallback on its own let a hub built with no explicit
	// CredsStore — the embedder shape, and the one these constructors tolerate —
	// serve evener/auth/apiKey/set while refusing the push with "credential push
	// requires a local credentials store".
	authStateRoot := hubAuthStateRoot(cfg)
	authController := newHubAuthControllerWithStore(authStateRoot, cfg.CredsStore)
	authController.reg = cfg.Registry
	authController.providersConfigPath = cfg.ProvidersConfigPath
	authController.noUserLayer = cfg.NoUserLayer
	var instancesController *hubInstancesController
	if cfg.Registry != nil {
		instancesController = &hubInstancesController{
			reg:                           cfg.Registry,
			providersConfigPath:           cfg.ProvidersConfigPath,
			auth:                          authController,
			providerAvailabilitySupported: cfg.AvailabilityProbe,
		}
		// The device login writes its record through the auth controller, so
		// the instances controller learns of that write here; otherwise the
		// next notice sweep would announce the login RPC's own write again.
		authController.copilotRecordAdopted = instancesController.adoptCopilotAuthSignature
		if observeInstancesController != nil {
			observeInstancesController(instancesController)
		}
	}
	// cfg.PluginManager, when the caller (newWebServer) already set it, is the
	// one Manager every plugin surface below shares: this controller,
	// registerPluginAutoUpgradeHandlers, and — via cfg, which
	// registerThreadHandlers below captures by value — hubThreadStart and
	// hubSpawnSlashCatalog's ResolveForLaunch. A caller that never builds
	// through newWebServer (most tests, and any embedder calling
	// newHubAppServer/newHubAppServerWithNavigation directly) leaves it nil:
	// this constructs one and wires it to this server itself, the same way
	// newWebServer wires cfg.PluginManager, so plugin/marketplace mutations
	// and checkNow on this server still broadcast rather than going silent.
	mgr := cfg.PluginManager
	if mgr == nil {
		mgr = plugins.NewManager(cfg.PluginRoot)
		wirePluginStoreBroadcast(mgr, server)
	}
	cfg.PluginManager = mgr
	mcpAuth, mcpAuthErr := newHubMCPAuthController(cfg)
	if mcpAuthErr != nil {
		hubLog.Warn("MCP OAuth credential store unavailable; MCP server overview runs degraded")
	}
	registerMCPOAuthHandlers(server, mcpAuth, func(params appwire.NotifyMCPServerOAuthLoginCompletedParams) {
		server.BroadcastAll(appwire.NotifyMCPServerOAuthLoginCompleted, params)
	})
	pluginsController := &hubPluginsController{mgr: mgr, launchConfigRoot: hubLaunchConfigRoot(cfg), log: hubLog}
	relay := newHubRelay(server, cfg, sources)
	if sources != nil {
		sources.SetOnSessionResumed(relay.resyncResumedThread)
	}
	if cfg.Roster != nil {
		cfg.Roster.SetOnFenceEnded(relay.resyncUnfencedSession)
		cfg.Roster.SetOnSubagentsServed(relay.resyncDelegates)
	}
	if observeHubRelay != nil {
		observeHubRelay(relay)
	}
	operations := registerThreadHandlers(server, cfg, sources, relay, hubLog, sessionControlOwners{navigation: navigation, resolve: resolve})
	schedules := newHubSchedules(cfg, sources, relay, operations, server)
	operations.schedules = schedules
	registerScheduleHandlers(server, schedules)
	registerThreadNameSetHandler(server, cfg, sources, navigation)
	registerAuthHandlers(server, authController)
	h := &harnessAdmin{cfg: cfg}
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerHarnessList, h.list)
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerHarnessAction, h.action)
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerHarnessSetMode, h.setMode)
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerHarnessDiagnostic, h.diagnostic)
	// The controller is constructed whenever a registry is wired because the
	// notices sweep needs its Copilot record observation even when no
	// providers.toml location resolves. Registration itself decides how much of
	// the instance surface that config state supports.
	registerInstanceHandlers(server, instancesController)
	// launch.toml is user-editable configuration, so its root is the config
	// root, not HubStateRoot (machine-generated state).
	launchController := newHubLaunchController(hubLaunchConfigRoot(cfg), cfg.APILogDefault)
	registerLaunchHandlers(server, launchController)
	registerPluginHandlers(server, pluginsController)
	registerNavigationReadHandler(server, navigation)
	registerArchivedListHandler(server, navigation)
	registerFavoriteHandler(server, cfg, navigation)
	registerActivityReadHandler(server, cfg, sources)
	registerSessionActivityHandlers(server, cfg, sources)
	// The notices read the same answers evener/auth/list and evener/plugin/list
	// give, through the controllers those methods use (S11).
	notices := &hubNotices{
		auth:        func() (appwire.AuthListResponse, error) { return authController.List(appwire.EmptyParams{}) },
		plugins:     pluginsController.NoticePlugins,
		pluginStamp: pluginsController.RegistryStamp,
		sources:     sources,
		roster:      cfg.Roster,
		remote:      cfg.RemoteThreadCache,
	}
	if instancesController != nil {
		notices.refreshProviders = instancesController.refreshProviderFile
	}
	registerNoticesHandler(server, notices)
	registerArchiveHandler(server, cfg, sources, func() *NavigationService { return navigation })
	registerDaemonHandlers(server, cfg, sources)
	registerPinSectionHandlers(server, cfg, navigation, resolve)
	registerSessionSeenHandler(server, cfg, navigation)
	registerMiscHandlers(server, cfg, sources, mcpAuth)
	// Component 08's host registry surface (add/list/status/remove from slice
	// 1; update from slice 2). Controller-local, never dials; add and remove
	// invalidate the manifest's sources, and an edit that changes the roots
	// retires and re-registers them, so the picker converges without a refresh
	// tick.
	// The manager, the live host registry, and the selected hub.toml path all
	// come from cfg — main.go threads the real sshconn.Manager, the one
	// registry shared with the attach handler, and the config path the
	// surface rewrites in place, so the surface is wired, not a
	// placeholder. It returns the manager so newWebServer can expose it
	// (main.go binds its event recorder to the SSH manager's lifecycle).
	hostManage := registerHostManageHandlers(server, sources, cfg, cfg.RemoteHostRegistry, navigation, hubLog)
	// The remnant fence reaches the attach path through the WebConfig seam: the
	// manager owns the durable teardown-remnant records and attach has no
	// manager handle of its own. It must be installed BEFORE the attach handler
	// is registered: registerHostAttachHandler takes cfg BY VALUE, so its
	// closure reads the field off the copy that call captures — assigning it
	// afterwards would leave the handler reading an empty seam and dialing over
	// a host whose teardown is still open.
	cfg.HostRemnantFence = hostManage.openRemnantID
	// Component 06's Connect action: the browser-reachable explicit attach
	// trigger. It wraps the Ensure-backed dialing seam and is the only method
	// that may dial a remote host on the user's behalf.
	registerHostAttachHandler(server, cfg, sources, cfg.RemoteHostRegistry, navigation)
	registerPluginAutoUpgradeHandlers(server, pluginsController.mgr)
	registerTranscriptDisplayHandlers(server, cfg.TranscriptDisplayStore)
	registerKeybindingsHandlers(server, cfg.KeybindingsStore)
	registerSpeechSettings(server, cfg)
	agentsDocStore := registerAgentsDocHandlers(server, hubAgentsDocPath(cfg))
	// Bridge-only: the host provisioning inventory and apply surface is served
	// by the agent's own hub for peers that hold the host bridge origin, never
	// forwarded from a browser. It reads and writes the hub's own providers.toml
	// through the instance controller, so a hub that builds no registry serves
	// no provisioning surface.
	if instancesController != nil {
		registerHostProvisionRemoteHandlers(server, hostProvisionRemoteDeps{
			configRoot: hubLaunchConfigRoot(cfg),
			instances:  instancesController,
			plugins:    pluginsController,
			agentsDoc:  agentsDocStore,
			userRoot:   hubUserConfigRoot(cfg),
		})
	}
	registerSkillDirsHandlers(server, hubLaunchConfigRoot(cfg))
	// Component 07a: the remote-admin proxy and its host-tagged config
	// notification fan-out. Nothing here reads or writes a credential.
	//
	// The fan-out is a server-lifetime worker, not a per-connection one: it must
	// stay subscribed while no browser is connected so that a host's config
	// change is still relayed when one returns, and it re-subscribes itself
	// across client reconnects. Its context is the RPC server's own lifetime
	// handle, which Shutdown cancels when shutdown begins. Bound
	// this way the fan-out stops with the server it belongs to: a hub server
	// recreated in-process no longer leaves the previous server's fan-outs
	// subscribed forever (one goroutine per remote host, each still holding the
	// old server's sources and broadcaster, which would also duplicate every
	// host notification once a replacement subscribed too). Pinned by
	// TestHostAdminFanOutStopsWhenServerShutdown here and by
	// TestHostAdminFanOutStopsWhenContextCanceled at the controller level.
	// The binding only holds if something actually shuts the server down: the
	// hub's top-level lifecycle drains it unconditionally on the way out
	// (main.go), not only on the tracing path, and does so before the SSH
	// manager closes the transports these fan-outs read from.
	// The returned controller owns the per-host fan-out wakeups: newWebServer
	// (web.go) keeps the handle so main.go can bind hostAttached to the
	// sshconn EventAttached path, waking a backoff-sleeping fan-out the
	// moment its host's fresh channel is installed.
	// The push gets that same store, with the error of resolving it when there
	// was none: a credentials.toml that cannot be read is then one fact both
	// surfaces answer from (the controller's writes refuse, and so does the
	// push) instead of a nil store one of them dereferences.
	credsStore, credsErr := authController.credentialStore()
	hostAdmin := registerHostAdminHandlers(server.Lifetime(), server, cfg.RemoteHostRegistry, sources, credsStore, credsErr)
	// The controller-side planner: it reads this hub's own authored state and
	// requests the host's secret-free inventory through the admin controller's
	// per-host dispatch seam. It is not bridge-only — a browser asks its own
	// hub what a named host would need — so it registers through the
	// host-management origin guard instead.
	registerHostProvisionHandlers(server, &hubHostProvisioner{
		hosts:      hostManage,
		admin:      hostAdmin,
		instances:  instancesController,
		plugins:    pluginsController,
		agentsDoc:  agentsDocStore,
		creds:      credsStore,
		credsErr:   credsErr,
		configRoot: hubLaunchConfigRoot(cfg),
		userRoot:   hubUserConfigRoot(cfg),
	})
	return server, hostAdmin, hostManage, notices, authController, schedules, mcpAuth
}

func normalizedAdmissionRef(params appwire.ThreadReadParams) string {
	if ref := strings.TrimSpace(params.Ref); ref != "" {
		return ref
	}
	if threadID := strings.TrimSpace(params.ThreadID); threadID != "" {
		return "local:" + threadID
	}
	return ""
}

// registerThreadHandlers registers the thread- and turn-lifecycle RPC handlers
// on the server. The relay closures (startRelay, startTurn, startRelayForThread)
// are constructed by newHubAppServer and passed in so the handlers close over
// the same relay state.
type sessionControlOwners struct {
	navigation *NavigationService
	resolve    topLevelSessionResolver
}

func registerThreadHandlers(
	server *appserver.Server,
	cfg hubcore.WebConfig,
	sources *appsource.Registry,
	relays *hubRelay,
	log *slog.Logger,
	owners ...sessionControlOwners,
) *sessionOperations {
	// evener/session/image is the AppWire counterpart of the local image routes:
	// the controller's host-qualified image routes proxy through it to the hub
	// that owns the session (multi-host component 05). It resolves only against
	// this hub's own local session state.
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerSessionImage, func(ctx context.Context, params appwire.SessionImageParams) (appwire.SessionImageResponse, error) {
		return sessionImageFromHub(ctx, cfg, sources, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerHTMLDisplayRead, func(ctx context.Context, params appwire.HTMLDisplayReadParams) (appwire.HTMLDisplayReadResponse, error) {
		return localHTMLDisplay(ctx, cfg, params)
	})
	// evener/session/document is the AppWire counterpart of the raw /doc/file
	// read, for the controller's /doc/file proxy (S7).
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerSessionDocument, func(ctx context.Context, params appwire.SessionDocumentParams) (appwire.SessionDocumentResponse, error) {
		return sessionDocumentFromHub(ctx, cfg, sources, params)
	})
	// evener/session/documentDownloadChunk answers one bounded window per request.
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerSessionDocumentChunk, func(ctx context.Context, params appwire.SessionDocumentChunkParams) (appwire.SessionDocumentChunkResponse, error) {
		return sessionDocumentChunkFromHub(ctx, cfg, sources, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerMutationStatus, func(ctx context.Context, params appwire.MutationStatusParams) (appwire.MutationStatusResponse, error) {
		return hubMutationStatus(ctx, cfg, sources, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodThreadList, func(ctx context.Context, params appwire.ThreadListParams) (appwire.ThreadListResponse, error) {
		return hubThreadList(ctx, cfg, sources, params)
	})
	operations := &sessionOperations{cfg: cfg, sources: sources, hubID: cfg.HubID, relays: relays, server: server}
	if len(owners) != 0 {
		operations.navigation, operations.resolve = owners[0].navigation, owners[0].resolve
	}

	readThread := operations.Read
	appserver.HandleTyped(server.Router(), appwire.MethodThreadRead, readThread)
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerThreadMetadataRead, operations.readMetadata)
	operations.install()
	operations.registerPeerHubs()
	operations.registerRemoteInput()
	// thread/unsubscribe drops only the calling connection's downstream
	// subscription — the browser's own read of a thread it is navigating away
	// from. The relay key is derived by the same helper thread/read's relay
	// uses (relayDeliveryTarget), so the removal lands on the exact registry
	// entry Subscribe created. That helper is deliberately NOT
	// threadRelayTarget: for a federated source (anything but the local
	// daemon) the ref's suffix wins over the caller's bare threadId, because
	// the ref is the stable identity that survives an identity replacement
	// while the thread's current ID moves. Keying such a read by the threadId
	// registered the relay under "host:<currentID>" while a ref-addressed
	// unsubscribe resolved "host:<stableRef>", so the downstream entry — and
	// the source-side subscription behind it — was never dropped. Both ends
	// must keep resolving through relayDeliveryTarget; re-deriving either from
	// threadRelayTarget reintroduces that mismatch. Resolution deliberately
	// uses the plain registry lookup without session activation because an
	// unsubscribe must not start a session just to stop delivering to it. When
	// no source resolves, the ref's own namespace (parsed from the ref itself)
	// is the best key available; Unsubscribe is conn-scoped and idempotent, so
	// a missed key costs only a subscription the connection-close cleanup
	// reaps anyway.
	appserver.HandleTyped(server.Router(), appwire.MethodThreadUnsubscribe, func(ctx context.Context, params appwire.ThreadUnsubscribeParams) (appwire.EmptyResponse, error) {
		source, err := sourceForThread(sources, params.Ref, params.ThreadID)
		if err != nil {
			if isTargetDeletedError(err) {
				return appwire.EmptyResponse{}, err
			}
			if parsed, parseErr := appwire.ParseRef(strings.TrimSpace(params.Ref)); parseErr == nil && parsed.SourceID != "" {
				appserver.Unsubscribe(ctx, parsed.SourceID+":"+parsed.ThreadID)
				return appwire.EmptyResponse{}, nil
			}
			appserver.Unsubscribe(ctx, "local:"+strings.TrimSpace(params.ThreadID))
			return appwire.EmptyResponse{}, nil
		}
		relayKey, _, keyErr := relayDeliveryTarget(source, appwire.ThreadReadParams{ThreadID: params.ThreadID, Ref: params.Ref})
		if keyErr != nil {
			return appwire.EmptyResponse{}, keyErr
		}
		appserver.Unsubscribe(ctx, relayKey)
		return appwire.EmptyResponse{}, nil
	})
	listThreadTurns := func(ctx context.Context, params appwire.ThreadTurnsListParams) (appwire.ThreadTurnsListResponse, error) {
		if err := appwire.ValidateThreadTurnsListParams(params); err != nil {
			return appwire.ThreadTurnsListResponse{}, err
		}
		markHistoryTarget(ctx, params.Ref, params.ThreadID)
		if params.TurnWindow != nil {
			// A window request is served by the same path the Manager's turns
			// operation uses: an initial window is a windowed read, and only a
			// cursor-bearing request resumes one. The plain item listing below
			// ignores a window entirely, and a saved session's window must come
			// from the past index instead of an empty cursor.
			return operations.turns(ctx, params)
		}
		params, err := appitempaging.ApplyBefore(params)
		if err != nil {
			return appwire.ThreadTurnsListResponse{}, err
		}
		// Live source first; fall back to the saved transcript (paged on the
		// hub) for past/not-loaded sessions.
		source, srcErr := sourceForThreadWithDeletionFence(ctx, cfg, sources, params.Ref, params.ThreadID)
		if isTargetDeletedError(srcErr) {
			return appwire.ThreadTurnsListResponse{}, srcErr
		}
		var live appwire.ThreadTurnsListResponse
		var liveErr error
		var liveItemHandled bool
		if srcErr == nil {
			_, liveItemNative := source.(appsource.ItemCandidateSource)
			live, liveItemHandled, liveErr = listItemTurns(ctx, source, params, log)
			if liveItemHandled && liveErr == nil && (!liveItemNative || len(live.Data) > 0) {
				return live, nil
			}
			if liveErr == nil && len(live.Data) > 0 {
				if meta, err := source.ReadThread(ctx, appwire.ThreadReadParams{Ref: params.Ref, ThreadID: params.ThreadID, IncludeTurns: false}); err == nil {
					// File-backed output-image enrichment is intentionally page-local
					// here: args can only be correlated from command-call items present
					// in this returned page (or on the completed item itself).
					thread := enrichSourcedThreadImages(source, appwire.Thread{
						ID:        meta.Thread.ID,
						SessionID: meta.Thread.SessionID,
						CWD:       meta.Thread.CWD,
						Turns:     live.Data,
					})
					live.Data = thread.Turns
				}
				return live, nil
			}
		}
		// A live peer that refused the outline view is alive; its full-view
		// pages are the answer, not an older saved-index outline.
		if appwire.IsOutlineUnsupported(liveErr) {
			return live, liveErr
		}
		saved, ok, pastErr := pastThreadTurnsList(ctx, cfg, params)
		if pastErr != nil {
			// The failed saved read inherits this read's own evidence: a ref no
			// served source owns, or a live read that named the session dead,
			// establishes absence. A bound source that failed some other way
			// leaves the owner unknown.
			stamp := unknownOwnerReadError
			switch {
			case srcErr != nil:
				stamp = savedHistoryStampFor(ctx, cfg, appwire.ThreadReadParams{Ref: params.Ref, ThreadID: params.ThreadID}, srcErr)
			case isDeadSessionError(liveErr):
				// A local route miss is not proof: the route lookup skips
				// confirmed incompatible owners, so ask the roster.
				stamp = savedHistoryStampFor(ctx, cfg, appwire.ThreadReadParams{Ref: params.Ref, ThreadID: params.ThreadID}, liveErr)
			}
			return appwire.ThreadTurnsListResponse{}, stamp(pastErr)
		}
		if ok {
			// A registered local route with no live owner is the archived
			// session's normal serving path, not a fallback: stamping it would
			// make clients treat an authoritative outline page as additive.
			archivedOutline := params.ItemsView == appwire.ItemsViewOutline &&
				rosterEstablishesAbsence(ctx, cfg, appwire.ThreadReadParams{Ref: params.Ref, ThreadID: params.ThreadID})
			if srcErr == nil && saved.ServingFacts != nil && !archivedOutline {
				facts := *saved.ServingFacts
				facts.FallbackReason = "live-read-empty"
				if liveErr != nil {
					facts.FallbackReason = "live-read-failed"
				}
				saved.ServingFacts = &facts
			}
			return saved, nil
		}
		if srcErr != nil {
			return appwire.ThreadTurnsListResponse{}, srcErr
		}
		return live, liveErr
	}
	appserver.HandleThreadHistory(server.Router(), readThread, listThreadTurns)
	appserver.HandleTyped(server.Router(), appwire.MethodThreadHistoryItemsFetch, operations.fetchHistoryItems)
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerSubagentPreview, func(ctx context.Context, params appwire.EvenerSubagentPreviewParams) (appwire.EvenerSubagentPreviewResponse, error) {
		ref := strings.TrimSpace(params.Ref)
		if ref == "" {
			return appwire.EvenerSubagentPreviewResponse{}, appwire.InvalidParams("ref required")
		}
		source, err := sourceForThreadWithDeletionFence(ctx, cfg, sources, ref, "")
		if err != nil {
			if isTargetDeletedError(err) {
				return appwire.EvenerSubagentPreviewResponse{}, err
			}
			preview, ok, pastErr := pastSubagentPreview(ctx, cfg, ref, params.Limit)
			if pastErr != nil {
				return appwire.EvenerSubagentPreviewResponse{}, pastErr
			}
			if ok {
				return preview, nil
			}
			return appwire.EvenerSubagentPreviewResponse{}, err
		}
		resp, err := source.ReadThread(ctx, appwire.ThreadReadParams{Ref: ref, IncludeTurns: true, ItemsView: "full"})
		if err != nil {
			preview, ok, pastErr := pastSubagentPreview(ctx, cfg, ref, params.Limit)
			if pastErr != nil {
				return appwire.EvenerSubagentPreviewResponse{}, pastErr
			}
			if ok {
				return preview, nil
			}
			return appwire.EvenerSubagentPreviewResponse{}, err
		}
		// A remote source returns the remote hub's origin-relative image routes,
		// which only resolve against the remote origin; neutralization must run
		// here exactly as it does on the thread/read path.
		resp.Thread = enrichSourcedThreadImages(source, resp.Thread)
		return subagentPreviewFromThread(resp.Thread, ref, params.Limit), nil
	})
	appserver.HandleTyped(server.Router(), appwire.MethodThreadStart, func(ctx context.Context, params appwire.ThreadStartParams) (appwire.ThreadStartResponse, error) {
		if err := appwire.ValidateOptionalClientMutationID(params.ClientMutationID); err != nil {
			return appwire.ThreadStartResponse{}, err
		}
		if err := validateHubVoicePresentation(ctx, params.Input, appwire.MethodThreadStart, ""); err != nil {
			return startRefused(err, params.ClientMutationID)
		}
		resp, err := hubThreadStart(ctx, cfg, sources, params)
		if err != nil {
			return appwire.ThreadStartResponse{}, err
		}
		if err := relays.startRelayForThread(ctx, resp.Thread); err != nil {
			// The start stands. Opening the session attaches again, and a
			// failure there is that read's error.
			log.Warn("Could not attach live updates to the started session", "ref", resp.Thread.Evener.Ref, "error", err)
		}
		return resp, nil
	})
	appserver.HandleTyped(server.Router(), appwire.MethodThreadResume, func(ctx context.Context, params appwire.ThreadResumeParams) (appwire.ThreadResumeResponse, error) {
		var (
			resp appwire.ThreadResumeResponse
			err  error
		)
		if params.Automatic {
			resp, err = hubThreadAutoResume(ctx, cfg, sources, params)
		} else {
			resp, err = hubThreadResume(ctx, cfg, sources, params)
		}
		if err != nil {
			return appwire.ThreadResumeResponse{}, err
		}
		if err := relays.startRelayForThread(ctx, resp.Thread); err != nil {
			return appwire.ThreadResumeResponse{}, err
		}
		return resp, nil
	})
	appserver.HandleTyped(server.Router(), appwire.MethodThreadFork, func(ctx context.Context, params appwire.ThreadForkParams) (appwire.ThreadForkResponse, error) {
		return hubThreadFork(ctx, cfg, sources, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodTurnStart, func(ctx context.Context, params appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
		if params.ManagerProof != nil {
			return appwire.TurnStartResponse{}, appwire.InvalidParams("actor metadata is not a human input argument")
		}
		if err := validateHubVoicePresentation(ctx, params.Input, appwire.MethodTurnStart, params.ExpectedInstanceID); err != nil {
			return appwire.TurnStartResponse{}, err
		}
		resp, err := operations.Start(ctx, params)
		endCrashRestartHoldAfterMessage(cfg, params.Ref, params.ThreadID, err)
		return resp, err
	})
	appserver.HandleTyped(server.Router(), appwire.MethodTurnSteer, func(ctx context.Context, params appwire.TurnSteerParams) (appwire.TurnSteerResponse, error) {
		if params.ManagerProof != nil {
			return appwire.TurnSteerResponse{}, appwire.InvalidParams("actor metadata is not a human input argument")
		}
		if err := validateHubVoicePresentation(ctx, params.Input, appwire.MethodTurnSteer, params.ExpectedInstanceID); err != nil {
			return appwire.TurnSteerResponse{}, err
		}
		resp, err := operations.Steer(ctx, params)
		endCrashRestartHoldAfterMessage(cfg, params.Ref, params.ThreadID, err)
		return resp, err
	})
	appserver.HandleTyped(server.Router(), appwire.MethodTurnInterrupt, func(ctx context.Context, params appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error) {
		if err := requireClientMutationID(params.ClientMutationID); err != nil {
			return appwire.TurnInterruptResponse{}, err
		}
		return interruptTurnControl(ctx, cfg, sources, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerACPPermissionResolve, operations.resolveACPPermission)
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerSandboxEscalationResolve, func(ctx context.Context, params appwire.SandboxEscalationResolveParams) (appwire.EmptyResponse, error) {
		if params.ManagerProof != nil {
			return appwire.EmptyResponse{}, appwire.InvalidParams("actor metadata is not a human approval argument")
		}
		return operations.resolveApproval(ctx, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerDelegateStop, func(ctx context.Context, params appwire.DelegateStopParams) (appwire.DelegateStopResponse, error) {
		return stopDelegateControl(ctx, cfg, sources, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerJobsStop, func(ctx context.Context, request appwire.SessionStopRequest) (appwire.SessionStopResponse, error) {
		if request.Job == nil && request.OwnedDelegate == nil {
			return appwire.SessionStopResponse{}, appwire.InvalidParams("job or owned_delegate mode required")
		}
		return operations.Stop(ctx, request)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodTurnQueue, func(ctx context.Context, params appwire.TurnQueueParams) (appwire.TurnQueueResponse, error) {
		if params.ManagerProof != nil {
			return appwire.TurnQueueResponse{}, appwire.InvalidParams("actor metadata is not a human input argument")
		}
		if err := validateHubVoicePresentation(ctx, params.Input, appwire.MethodTurnQueue, params.ExpectedInstanceID); err != nil {
			return appwire.TurnQueueResponse{}, err
		}
		resp, err := operations.Queue(ctx, params)
		endCrashRestartHoldAfterMessage(cfg, params.Ref, "", err)
		return resp, err
	})
	appserver.HandleTyped(server.Router(), appwire.MethodTurnDrainAsSteer, func(ctx context.Context, params appwire.TurnDrainAsSteerParams) (appwire.TurnDrainAsSteerResponse, error) {
		if params.ManagerProof != nil {
			return appwire.TurnDrainAsSteerResponse{}, appwire.InvalidParams("actor metadata is not a human input argument")
		}
		if err := validateHubVoicePresentation(ctx, params.Input, appwire.MethodTurnDrainAsSteer, params.ExpectedInstanceID); err != nil {
			return appwire.TurnDrainAsSteerResponse{}, err
		}
		if err := validateAppWireInputItems(params.Input); err != nil {
			return appwire.TurnDrainAsSteerResponse{}, appwire.InvalidParams(err.Error())
		}
		if err := requireClientMutationID(params.ClientMutationID); err != nil {
			return appwire.TurnDrainAsSteerResponse{}, err
		}
		resp, err := relayOwnedMutation(ctx, cfg, sources, params.Ref, "", params.ClientMutationID, func(source appsource.Source) (appwire.TurnDrainAsSteerResponse, error) {
			if err := ensureSkillInputSupported(ctx, source, params.Ref, "", params.Input); err != nil {
				return appwire.TurnDrainAsSteerResponse{}, err
			}
			return source.DrainAsSteer(ctx, params)
		})
		err = adoptCallerMutationResult(&resp.Receipt, err, params.ClientMutationID)
		endCrashRestartHoldAfterMessage(cfg, params.Ref, "", err)
		return resp, err
	})
	appserver.HandleTyped(server.Router(), appwire.MethodTurnPromoteQueuedAsSteer, func(ctx context.Context, params appwire.TurnPromoteQueuedAsSteerParams) (appwire.TurnPromoteQueuedAsSteerResponse, error) {
		if params.ManagerProof != nil {
			return appwire.TurnPromoteQueuedAsSteerResponse{}, appwire.InvalidParams("actor metadata is not a human input argument")
		}
		resp, err := promoteQueuedControl(ctx, cfg, sources, params)
		endCrashRestartHoldAfterMessage(cfg, params.Ref, "", err)
		return resp, err
	})
	appserver.HandleTyped(server.Router(), appwire.MethodTurnCancelQueued, func(ctx context.Context, params appwire.TurnCancelQueuedParams) (appwire.TurnCancelQueuedResponse, error) {
		if params.Index < 0 {
			return appwire.TurnCancelQueuedResponse{}, appwire.InvalidParams("index must be >= 0")
		}
		if err := requireClientMutationID(params.ClientMutationID); err != nil {
			return appwire.TurnCancelQueuedResponse{}, err
		}
		if strings.TrimSpace(params.ExpectedEntryID) == "" {
			return appwire.TurnCancelQueuedResponse{}, appwire.InvalidParams("expectedEntryId is required")
		}
		resp, err := relayOwnedMutation(ctx, cfg, sources, params.Ref, "", params.ClientMutationID, func(source appsource.Source) (appwire.TurnCancelQueuedResponse, error) {
			return source.CancelQueued(ctx, params)
		})
		err = adoptCallerMutationResult(&resp.Receipt, err, params.ClientMutationID)
		return resp, err
	})
	appserver.HandleTyped(server.Router(), appwire.MethodThreadClear, func(ctx context.Context, params appwire.ThreadClearParams) (appwire.ThreadClearResponse, error) {
		return clearThreadControl(ctx, cfg, sources, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodThreadCompactStart, func(ctx context.Context, params appwire.ThreadCompactStartParams) (appwire.EmptyResponse, error) {
		return appwire.EmptyResponse{}, compactThreadWithResume(ctx, cfg, sources, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerThreadForceStop, func(ctx context.Context, params appwire.ThreadForceStopParams) (appwire.EmptyResponse, error) {
		return appwire.EmptyResponse{}, forceStopThread(ctx, cfg, params, sources)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodThreadShutdown, func(ctx context.Context, params appwire.ThreadShutdownParams) (appwire.EmptyResponse, error) {
		return appwire.EmptyResponse{}, shutdownThreadTolerateExited(ctx, cfg, sources, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodThreadModelSet, func(ctx context.Context, params appwire.ThreadModelSetParams) (appwire.EmptyResponse, error) {
		return appwire.EmptyResponse{}, setThreadModelWithResume(ctx, cfg, sources, relays, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodThreadVisionModelSet, func(ctx context.Context, params appwire.ThreadVisionModelSetParams) (appwire.EmptyResponse, error) {
		return appwire.EmptyResponse{}, setThreadVisionModelWithResume(ctx, cfg, sources, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodThreadReasoningEffortSet, func(ctx context.Context, params appwire.ThreadReasoningEffortSetParams) (appwire.EmptyResponse, error) {
		return setReasoningEffortControl(ctx, cfg, sources, relays, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodGoalSet, func(ctx context.Context, params appwire.GoalSetParams) (appwire.GoalSetResponse, error) {
		return setGoalWithResume(ctx, cfg, sources, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodNotesHumanSet, func(ctx context.Context, params appwire.NotesHumanSetParams) (appwire.NotesHumanSetResponse, error) {
		resp, err := setNotesHumanWithResume(ctx, cfg, sources, params)
		err = adoptCallerMutationResult(&resp.Receipt, err, params.ClientMutationID)
		return resp, err
	})
	appserver.HandleTyped(server.Router(), appwire.MethodUrlsRemove, func(ctx context.Context, params appwire.UrlsRemoveParams) (appwire.UrlsRemoveResponse, error) {
		resp, err := removeURLWithResume(ctx, cfg, sources, params)
		return resp, adoptFailureClientMutationID(err, params.ClientMutationID)
	})
	return operations
}

// registerAuthHandlers registers the evener/auth/* RPC handlers, routed to the
// auth controller. Successful mutations broadcast evener/auth/updated.
func registerAuthHandlers(server *appserver.Server, authController *hubAuthController) {
	// The controller owns the post-commit notification (#6224): a credential or
	// OAuth write that landed broadcasts once, through notifyAuthWrite's own
	// rules, and the handlers below cannot pair a write with a second one.
	authController.OnCommitted(func(committed authCommitted) {
		notifyAuthWrite(server, committed.Err, committed.Status, committed.OriginClientID)
	})
	// A credential rejection appearing or clearing changes the instance's
	// status (its Error) with no write behind it, so it is announced the way a
	// write is: clients re-read statuses on evener/auth/updated. It is set here,
	// before the server serves, and never again: probes read it unlocked.
	authController.credentialRejectionChanged = func(name string) {
		status, err := authController.Status(appwire.AuthStatusParams{Provider: name})
		if err != nil {
			notifyInstanceUpdated(server, "")
			return
		}
		notifyAuthUpdated(server, status.Provider, status.ActiveSource, "")
	}
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerAuthStatus, func(_ context.Context, params appwire.AuthStatusParams) (appwire.AuthStatusResponse, error) {
		return authController.Status(params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerAuthTest, func(ctx context.Context, params appwire.AuthTestParams) (appwire.AuthTestResponse, error) {
		return authController.TestCredentials(ctx, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerAuthLoginStart, func(_ context.Context, params appwire.AuthLoginStartParams) (appwire.AuthLoginStartResponse, error) {
		return authController.LoginStart(params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerAuthLoginComplete, func(ctx context.Context, params appwire.AuthLoginCompleteParams) (appwire.AuthLoginCompleteResponse, error) {
		return authController.LoginComplete(ctx, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerAuthLogout, func(ctx context.Context, params appwire.AuthLogoutParams) (appwire.AuthLogoutResponse, error) {
		return authController.Logout(params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerAuthList, func(_ context.Context, params appwire.EmptyParams) (appwire.AuthListResponse, error) {
		return authController.List(params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerAuthApiKeySet, func(ctx context.Context, params appwire.AuthApiKeySetParams) (appwire.AuthStatusResponse, error) {
		return authController.ApiKeySet(params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerAuthApiKeyClear, func(ctx context.Context, params appwire.AuthApiKeyClearParams) (appwire.AuthStatusResponse, error) {
		return authController.ApiKeyClear(params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerAuthApiKeyConditionalSet, func(ctx context.Context, params appwire.ApiKeyConditionalSetParams) (appwire.ApiKeyConditionalSetResponse, error) {
		return authController.ApiKeyConditionalSet(params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerAuthCredentialJsonSet, func(ctx context.Context, params appwire.AuthCredentialJsonSetParams) (appwire.AuthStatusResponse, error) {
		return authController.CredentialJsonSet(params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerAuthDeviceStart, func(ctx context.Context, params appwire.AuthDeviceStartParams) (appwire.AuthDeviceStartResponse, error) {
		return authController.DeviceStart(ctx, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerAuthDevicePoll, func(ctx context.Context, params appwire.AuthDevicePollParams) (appwire.AuthDevicePollResponse, error) {
		return authController.DevicePoll(ctx, params)
	})
}

// instanceRenameError is what the Edit handler returns to the client. A rename
// that stood but could not carry the instance's credentials carries
// ErrorInstanceRenamePersisted, so the client reports the standing rename and
// steers to the new name - the old name is gone and re-issuing the rename can
// only fail on a missing instance - instead of a failed save. Every other
// failure is returned unchanged. The bool says whether the rename stood, which
// is also what the controller's commit port announces on.
func instanceRenameError(err error) (bool, error) {
	if _, persisted := errors.AsType[renamePersistedError](err); persisted {
		return true, appwire.InstanceRenamePersisted(err.Error())
	}
	return false, err
}

// instanceRemoveError is what the Remove handler returns to the client. A
// removal whose credential deletion applied before a later step failed carries
// ErrorInstanceRemoveApplied, so the client reconciles the standing removal -
// closing the confirmation, re-reading the listing, and dropping what it
// retained for the name - instead of presenting a failed remove whose retry
// targets an instance that is already gone. Every other failure is returned
// unchanged. The bool says whether the removal stood, which is also what the
// controller's commit port announces on.
func instanceRemoveError(err error) (bool, error) {
	if _, applied := errors.AsType[removeAppliedError](err); applied {
		return true, appwire.InstanceRemoveApplied(err.Error())
	}
	return false, err
}

// registerInstanceHandlers registers the read-only evener/instance/list surface
// first, then the mutations that need an editable providers.toml location.
// With no config path the list stays available so the pane can show the
// built-ins and the diagnostic that says why writes are off, while every
// mutator stays unregistered. Successful mutations broadcast
// evener/auth/updated (see notifyInstanceUpdated) so every other connected
// client refetches its now-stale instance list.
func registerInstanceHandlers(server *appserver.Server, instancesController *hubInstancesController) {
	if instancesController == nil {
		return
	}
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerInstanceList, func(_ context.Context, _ appwire.EmptyParams) (appwire.InstanceListResponse, error) {
		return instancesController.List(), nil
	})
	if instancesController.providersConfigPath == "" {
		return
	}
	// The controller owns the post-commit notification (#6224): every mutation
	// that reports an applied change broadcasts once. Only a cleanly applied
	// write echoes the caller's own originClientId, so that client recognizes
	// its own change; an applied write that still returned an error broadcasts
	// without one, because the issuing client cannot treat an errored mutation's
	// echo as its own success - the broadcast can beat the failing reply, and
	// consuming the marker then would suppress the invalidation a failed
	// operation owes.
	instancesController.OnCommitted(func(committed instanceCommitted) {
		if committed.Err != nil {
			notifyInstanceUpdated(server, "")
			return
		}
		notifyInstanceUpdated(server, committed.OriginClientID)
	})
	// apply performs the mutation and returns the listing to answer with; the
	// controller's commit port owns the broadcast. A create or edit passes its
	// lock-scoped capture (see Create and Edit); the rest answer with a fresh
	// List() via listAfter.
	instanceWrite := func(apply func() (appwire.InstanceListResponse, error)) (appwire.InstanceListResponse, error) {
		list, err := apply()
		if err != nil {
			return appwire.InstanceListResponse{}, err
		}
		return list, nil
	}
	listAfter := func(mutate func() error) func() (appwire.InstanceListResponse, error) {
		return func() (appwire.InstanceListResponse, error) {
			if err := mutate(); err != nil {
				return appwire.InstanceListResponse{}, err
			}
			return instancesController.List(), nil
		}
	}
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerInstanceCreate, func(_ context.Context, params appwire.InstanceCreateParams) (appwire.InstanceListResponse, error) {
		return instanceWrite(func() (appwire.InstanceListResponse, error) {
			return instancesController.Create(params)
		})
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerInstanceEdit, func(_ context.Context, params appwire.InstanceEditParams) (appwire.InstanceListResponse, error) {
		if err := refuseEditSetClearPair(params); err != nil {
			return appwire.InstanceListResponse{}, err
		}
		return instanceWrite(func() (appwire.InstanceListResponse, error) {
			list, err := instancesController.Edit(params)
			if err == nil {
				return list, nil
			}
			// A rename that persisted before it failed is a write that stands,
			// so it is announced (writeApplied, which the mutation folded onto
			// its error) and the error goes back carrying
			// ErrorInstanceRenamePersisted, so the client that asked reports the
			// standing rename rather than a failed save.
			persisted, wireErr := instanceRenameError(err)
			if persisted {
				return list, writeApplied(wireErr)
			}
			return list, wireErr
		})
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerInstanceRemove, func(_ context.Context, params appwire.InstanceRemoveParams) (appwire.InstanceListResponse, error) {
		return instanceWrite(func() (appwire.InstanceListResponse, error) {
			// A removal whose credential deletion applied before it failed is a
			// write that stands, so it is announced (writeApplied, which the
			// mutation folded onto its error) and the error goes back carrying
			// ErrorInstanceRemoveApplied, so the client that asked reconciles the
			// standing removal rather than a failed remove it would retry.
			applied, wireErr := instanceRemoveError(instancesController.Remove(params))
			if applied {
				return appwire.InstanceListResponse{}, writeApplied(wireErr)
			}
			if wireErr != nil {
				return appwire.InstanceListResponse{}, wireErr
			}
			return instancesController.List(), nil
		})
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerInstanceSetDefault, func(_ context.Context, params appwire.InstanceSetDefaultParams) (appwire.InstanceListResponse, error) {
		return instanceWrite(listAfter(func() error { return instancesController.SetDefault(params) }))
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerInstanceSetDisabled, func(_ context.Context, params appwire.InstanceSetDisabledParams) (appwire.InstanceListResponse, error) {
		return instanceWrite(listAfter(func() error { return instancesController.SetDisabled(params) }))
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerInstanceSetModelDisabled, func(_ context.Context, params appwire.InstanceSetModelDisabledParams) (appwire.InstanceListResponse, error) {
		return instanceWrite(listAfter(func() error { return instancesController.SetModelDisabled(params) }))
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerInstanceRefreshModels, func(ctx context.Context, params appwire.InstanceRefreshModelsParams) (appwire.InstanceListResponse, error) {
		return instanceWrite(listAfter(func() error { return instancesController.RefreshModels(ctx, params) }))
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerInstanceModelGet, func(_ context.Context, params appwire.InstanceModelGetParams) (appwire.InstanceModelDetailResponse, error) {
		return instancesController.GetModel(params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerInstanceModelEdit, func(_ context.Context, params appwire.InstanceModelEditParams) (appwire.InstanceModelEditResponse, error) {
		var resp appwire.InstanceModelEditResponse
		if err := instancesController.EditModel(params, &resp); err != nil {
			return appwire.InstanceModelEditResponse{}, err
		}
		return resp, nil
	})
}

// registerLaunchHandlers registers the evener/launch/* RPC handlers, routed to the
// launch controller. Successful layer/trust mutations broadcast evener/launch/updated.
func registerLaunchHandlers(server *appserver.Server, launchController *hubLaunchController) {
	// The controller owns the post-commit notification (#6224): a layer or trust
	// write that applied broadcasts once, including the applied-with-error case.
	// Wiring the port here removes the manual pairing a new handler could forget.
	launchController.OnCommitted(func(committed launchCommitted) {
		notifyLaunchUpdated(server, committed.CWD, committed.Layer)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerLaunchResolve, func(ctx context.Context, params appwire.LaunchConfigResolveParams) (appwire.LaunchConfigResolved, error) {
		return launchController.Resolve(ctx, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerLaunchSchema, func(ctx context.Context, params appwire.EmptyParams) (appwire.LaunchOptionSchemaResponse, error) {
		return launchController.Schema(ctx, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerLaunchGetLayer, func(ctx context.Context, params appwire.LaunchConfigGetLayerParams) (appwire.LaunchConfigLayer, error) {
		return launchController.GetLayer(ctx, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerLaunchSetLayer, func(ctx context.Context, params appwire.LaunchConfigSetLayerParams) (appwire.LaunchConfigResolved, error) {
		return launchController.SetLayer(ctx, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerLaunchTrustRepo, func(ctx context.Context, params appwire.LaunchConfigTrustRepoParams) (appwire.LaunchConfigResolved, error) {
		return launchController.TrustRepo(ctx, params)
	})
}

// registerPluginHandlers registers the evener/marketplace/* and evener/plugin/*
// RPC handlers, routed to the plugins controller. Every mutation here runs
// through pluginsController.mgr, which newWebServer wires (wirePluginStoreBroadcast)
// to broadcast evener/marketplace/updated and/or evener/plugin/updated for
// whatever its own lockStore session actually wrote — the sole notification
// path for this surface; no handler below calls
// notifyMarketplaceUpdated/notifyPluginUpdated itself.
func registerPluginHandlers(server *appserver.Server, pluginsController *hubPluginsController) {
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerMarketplaceList, func(ctx context.Context, _ appwire.EmptyParams) (appwire.MarketplaceListResponse, error) {
		return pluginsController.ListMarketplaces(ctx)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerMarketplaceAdd, func(ctx context.Context, params appwire.MarketplaceAddParams) (appwire.MarketplaceListResponse, error) {
		return pluginsController.AddMarketplace(ctx, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerMarketplaceRemove, func(ctx context.Context, params appwire.MarketplaceNameParams) (appwire.MarketplaceListResponse, error) {
		return pluginsController.RemoveMarketplace(ctx, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerMarketplaceRefresh, func(ctx context.Context, params appwire.MarketplaceNameParams) (appwire.MarketplaceListResponse, error) {
		return pluginsController.RefreshMarketplace(ctx, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerMarketplaceEdit, func(ctx context.Context, params appwire.MarketplaceEditParams) (appwire.MarketplaceListResponse, error) {
		return pluginsController.EditMarketplace(ctx, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerMarketplaceBrowse, func(ctx context.Context, params appwire.MarketplaceBrowseParams) (appwire.MarketplaceBrowseResponse, error) {
		return pluginsController.Browse(ctx, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerPluginList, func(ctx context.Context, _ appwire.EmptyParams) (appwire.PluginListResponse, error) {
		return pluginsController.ListPlugins(ctx)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerPluginComponents, func(ctx context.Context, params appwire.PluginComponentsParams) (appwire.PluginComponentsResponse, error) {
		return pluginsController.Components(ctx, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerPluginPreview, func(ctx context.Context, params appwire.PluginPreviewParams) (appwire.PluginPreviewResponse, error) {
		return pluginsController.Preview(ctx, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerPluginInstall, func(ctx context.Context, params appwire.PluginRefParams) (appwire.PluginListResponse, error) {
		return pluginsController.Install(ctx, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerPluginUpgrade, func(ctx context.Context, params appwire.PluginRefParams) (appwire.PluginListResponse, error) {
		return pluginsController.Upgrade(ctx, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerPluginRemove, func(ctx context.Context, params appwire.PluginRefParams) (appwire.PluginListResponse, error) {
		return pluginsController.Remove(ctx, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerPluginEnable, func(ctx context.Context, params appwire.PluginRefParams) (appwire.PluginListResponse, error) {
		return pluginsController.Enable(ctx, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerPluginDisable, func(ctx context.Context, params appwire.PluginRefParams) (appwire.PluginListResponse, error) {
		return pluginsController.Disable(ctx, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerPluginSetAutoUpgrade, func(ctx context.Context, params appwire.PluginSetAutoUpgradeParams) (appwire.PluginListResponse, error) {
		return pluginsController.SetAutoUpgrade(ctx, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerPluginCheckUpdates, func(ctx context.Context, _ appwire.EmptyParams) (appwire.PluginListResponse, error) {
		return pluginsController.CheckUpdates(ctx)
	})
}

// notifyMarketplaceUpdated broadcasts a evener/marketplace/updated notification
// to all connected clients.
func notifyMarketplaceUpdated(server hostNotificationBroadcaster) {
	server.BroadcastAll(appwire.NotifyEvenerMarketplaceUpdated, map[string]string{})
}

// notifyPluginUpdated broadcasts a evener/plugin/updated notification to all
// connected clients.
func notifyPluginUpdated(server hostNotificationBroadcaster) {
	server.BroadcastAll(appwire.NotifyEvenerPluginUpdated, map[string]string{})
}

// wirePluginStoreBroadcast installs an OnStoreChanged callback (issue #1634)
// on mgr that broadcasts evener/marketplace/updated and/or
// evener/plugin/updated for whatever a lockStore session actually wrote —
// the sole path that broadcasts a plugin-store write reaching every Manager
// this package constructs: the RPC handlers above, the auto-upgrade daemon
// and its checkNow handler, hubSeedDefaults, hubPluginGC, and the resolver
// path a launch reaches through cfg.PluginManager, without any of them
// needing to call notify*/know this happened.
//
// server takes hostNotificationBroadcaster (app_host_admin.go), the same
// *appserver.Server-shaped seam the host-admin fan-out tests drive with a
// recorder, rather than *appserver.Server itself, so a test can assert on
// the real broadcasts this sends without standing up a connection.
func wirePluginStoreBroadcast(mgr *plugins.Manager, server hostNotificationBroadcaster) {
	mgr.OnStoreChanged(func(changed plugins.StoreChanged) {
		if changed.Marketplaces {
			notifyMarketplaceUpdated(server)
		}
		if changed.Plugins {
			notifyPluginUpdated(server)
		}
	})
}

// recentProjectDirsLimit is the session creation flows' path-dropdown option
// count (issue #35): the 15 most recently used projects.
const recentProjectDirsLimit = 15

// registerMiscHandlers registers hub RPC handlers that are not owned by a
// focused controller registration.
func registerMiscHandlers(server *appserver.Server, cfg hubcore.WebConfig, sources *appsource.Registry, mcpAuth *hubMCPAuthController) {
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerUpgrade, hubUpgrade)
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerUpdateCheck, hubUpdateCheck)
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerUpdateApply, hubUpdateApply)
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerHubRestart, hubRestart)
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerSearch, func(ctx context.Context, params appwire.SearchParams) (appwire.SearchResponse, error) {
		return hubSearch(ctx, cfg, params, time.Now())
	})
	appserver.HandleTyped(server.Router(), appwire.MethodModelList, func(ctx context.Context, params appwire.ModelListParams) (appwire.ModelListResponse, error) {
		return hubModelList(ctx, cfg, sources, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerTasksList, func(ctx context.Context, params appwire.TaskListParams) (appwire.TaskListResponse, error) {
		return hubTasksList(ctx, cfg, sources, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerJobsList, func(ctx context.Context, params appwire.JobsListParams) (appwire.JobsListResponse, error) {
		return hubJobsList(ctx, cfg, sources, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerJobsOutput, func(ctx context.Context, params appwire.JobsOutputParams) (appwire.JobsOutputResponse, error) {
		return hubJobsOutput(ctx, cfg, sources, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerJobsGet, func(ctx context.Context, params appwire.JobsGetParams) (appwire.JobsGetResponse, error) {
		return hubJobsGet(ctx, cfg, sources, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerThreadTranscriptsList, func(ctx context.Context, params appwire.ThreadTranscriptListParams) (appwire.ThreadTranscriptListResponse, error) {
		return hubThreadTranscriptList(ctx, cfg, sources, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerPathsComplete, func(_ context.Context, params appwire.PathsCompleteParams) (appwire.PathsCompleteResponse, error) {
		return fspaths.CompletePaths(params)
	})
	fileSearch := newFileSearchService(cfg, sources)
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerFilesSearch, func(ctx context.Context, params appwire.FilesSearchParams) (appwire.FilesSearchResponse, error) {
		return fileSearch.Search(ctx, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerDirsCreate, func(_ context.Context, params appwire.DirsCreateParams) (appwire.DirsCreateResponse, error) {
		return hubDirsCreate(cfg, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerProjectsRecent, func(_ context.Context, params appwire.ProjectsRecentParams) (appwire.ProjectsRecentResponse, error) {
		limit := params.Limit
		if limit <= 0 {
			limit = recentProjectDirsLimit
		}
		// Non-nil even when there is nothing to report: a nil slice marshals as
		// JSON null, which contradicts the wire type's own non-nullable
		// `data: string[]` and crashes any client that trusts it.
		dirs := []string{}
		if cfg.Past != nil {
			dirs = append(dirs, cfg.Past.RecentProjectDirs(limit)...)
		}
		return appwire.ProjectsRecentResponse{Data: dirs}, nil
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerPathValidate, func(_ context.Context, params appwire.PathValidateParams) (appwire.PathValidateResponse, error) {
		return fspaths.ValidateLaunchPath(params), nil
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerGitHead, func(ctx context.Context, params appwire.GitHeadParams) (appwire.GitHeadResponse, error) {
		return hubGitHead(ctx, cfg, params), nil
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerHarnessesList, func(context.Context, appwire.HarnessListParams) (appwire.HarnessListResponse, error) {
		list, err := launchHarnessDescriptors()
		return appwire.HarnessListResponse{Data: list}, err
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerHarnessOptions, func(ctx context.Context, params appwire.HarnessOptionsParams) (appwire.HarnessOptionsResponse, error) {
		return hubHarnessOptions(ctx, cfg, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerCommandList, func(ctx context.Context, _ appwire.EmptyParams) (appwire.CommandListResponse, error) {
		return hubCommandList(ctx, cfg)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerSpawnSlashCatalog, func(ctx context.Context, params appwire.SpawnSlashCatalogParams) (appwire.SpawnSlashCatalogResponse, error) {
		return hubSpawnSlashCatalog(ctx, cfg, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerSettingsOverview, func(ctx context.Context, _ appwire.EmptyParams) (appwire.SettingsOverviewResponse, error) {
		return hubSettingsOverview(ctx, cfg, mcpAuth)
	})
}

// hubCommandList answers evener/command/list by loading every plugin a real
// session would load — internal/plugins.Manager.ResolveForLaunch (explicit
// --plugin-dir-equivalent PluginDirs first, then every installed+enabled
// registry entry) — and flattening their discovered slash commands into a
// catalog. This used to mirror discoverPluginsForSettings's display-only scan
// (web_settings.go, pluginDirsFromConfig: an immediate-subdirectory glob of
// the plugin store) instead, which could never see a plugin installed via the
// marketplace/registry system (living at cache/<marketplace>/<plugin>/<sha>,
// not a direct child of the plugins root) — so a registry-installed plugin's
// commands never appeared here even though a spawned session loaded them.
// The hub catalog combines enabled plugin commands with evener-wide commands.
// Evener-wide discovery receives a nil environment because the hub is
// multi-project: project commands are per-session and must never appear here.
// Loading is fail-soft (plugin.LoadAllFailSoft), so one broken or mid-edit
// plugin dir cannot blank out the whole command catalog.
func hubCommandList(ctx context.Context, cfg hubcore.WebConfig) (appwire.CommandListResponse, error) {
	resolution, err := hubResolvePlugins(ctx, cfg.PluginRoot, cfg.PluginDirs, nil, cfg.PluginManager)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "warning: listing plugins: %v\n", err)
	}
	loaded, _ := plugin.LoadAllFailSoft(resolution.SelectedDirs)
	evenerwide, _ := plugin.DiscoverEvenerWideCommands(nil)
	merged := plugin.MergeCommands(loaded, evenerwide)
	var commands []appwire.CommandDescriptor
	for _, cmd := range merged {
		commands = append(commands, appwire.CommandDescriptor{
			Name:         cmd.Name,
			PluginName:   cmd.PluginName,
			Description:  cmd.Description,
			ArgumentHint: cmd.ArgumentHint,
			Source:       cmd.Source,
		})
	}
	sortCommandDescriptors(commands)
	return appwire.CommandListResponse{Commands: commands}, nil
}

// sortCommandDescriptors orders command rows by (Name, PluginName, Source).
// It is stable so rows with equal keys keep their discovery order instead of
// shuffling nondeterministically under sort.Slice's unstable pdqsort.
func sortCommandDescriptors(commands []appwire.CommandDescriptor) {
	slices.SortStableFunc(commands, func(a, b appwire.CommandDescriptor) int {
		if c := cmp.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		if c := cmp.Compare(a.PluginName, b.PluginName); c != 0 {
			return c
		}
		return cmp.Compare(a.Source, b.Source)
	})
}

// notifyAuthUpdated broadcasts a evener/auth/updated notification to all connected clients.
// originClientId is the originating client's own id, echoed back from the
// mutation that produced this broadcast; empty when the caller sent none.
func notifyAuthUpdated(server *appserver.Server, provider, activeSource, originClientId string) {
	// Still map[string]string, not appwire.EvenerAuthUpdatedParams (kcb5):
	// provider/activeSource (from AuthStatus) are legitimately empty when no
	// provider is active, but this map always emits both keys anyway; both
	// fields are tagged `omitempty` on the struct, so a typed literal would
	// drop them whenever blank. Not provably byte-identical; left as a map.
	payload := map[string]string{
		"provider":     provider,
		"activeSource": activeSource,
	}
	// The originator id rides along only when the caller sent one. An empty
	// value (the TUI, an older web build) must leave the payload exactly as it
	// was before the field existed: consumers with no id on the notification
	// keep their provider-plus-timing fallback, and one that would see an
	// empty-string id would attribute nothing.
	if originClientId != "" {
		payload["originClientId"] = originClientId
	}
	server.BroadcastAll(appwire.NotifyEvenerAuthUpdated, payload)
}

// notifyAuthWrite broadcasts what a credential or OAuth write actually
// knows. A clean read (err == nil) has the real provider and active source,
// so it broadcasts those. A write that applied but whose status read failed
// (writeApplied's shape) has neither: status is the read's own zero-value
// fallback (AuthStatusResponse{Provider: name}, ActiveSource == ""), and
// broadcasting that would announce "nothing active" as fact when the truth
// was never read. That case broadcasts the no-data form notifyInstanceUpdated
// uses instead, so clients refetch rather than adopt a fabricated
// activeSource. A write that never applied broadcasts nothing.
func notifyAuthWrite(server *appserver.Server, err error, status appwire.AuthStatusResponse, originClientID string) {
	switch {
	case err == nil:
		notifyAuthUpdated(server, status.Provider, status.ActiveSource, originClientID)
	case writeDidApply(err):
		// The no-data form, deliberately WITHOUT the origin. The originating
		// credential mutation failed, so it cannot attribute this broadcast as
		// its own success anyway - and echoing the origin would make this
		// provider-less broadcast structurally identical to a provider-instance
		// echo, letting it consume an instance mutation's marker and turn that
		// mutation's own echo foreign.
		notifyInstanceUpdated(server, "")
	}
}

// notifyInstanceUpdated broadcasts a evener/auth/updated notification to all
// connected clients after a provider-instance CRUD mutation (create, edit,
// remove, setDefault, setModelDisabled, refreshModels), and it is also the
// no-data form notifyAuthWrite uses for a credential write that applied but
// whose status read failed. It deliberately reuses the auth/updated channel
// rather than minting a new notification type: the client-side handler
// (notifications.js) already treats evener/auth/updated as payload-agnostic —
// "credentials or instances changed, refetch" — reloading both the instances
// panel and the providers settings tab on receipt.
//
// Provider and activeSource stay empty: there is no single provider/activeSource
// pair that honestly summarizes "the instance list changed." originClientId is
// the originating client's own id, echoed back from the mutation that produced
// this broadcast so that client can recognize its own echo by id instead of
// refetching as if another client had changed the list; empty when the caller
// sent none (an older build, the TUI), which leaves the payload exactly as it
// was before the field existed. The credential no-data form notifyAuthWrite
// uses passes no origin even when the caller sent one: that caller's own marker
// was retired by the failure, so the broadcast is unattributable, and carrying
// an id would make it look like a provider-instance echo to the SDK.
func notifyInstanceUpdated(server *appserver.Server, originClientId string) {
	server.BroadcastAll(appwire.NotifyEvenerAuthUpdated, appwire.EvenerAuthUpdatedParams{OriginClientId: originClientId})
}

// notifyLaunchUpdated broadcasts a evener/launch/updated notification to all connected clients.
func notifyLaunchUpdated(server *appserver.Server, cwd, layer string) {
	server.BroadcastAll(appwire.NotifyEvenerLaunchUpdated, appwire.EvenerLaunchUpdatedParams{
		CWD:   cwd,
		Layer: layer,
	})
}
