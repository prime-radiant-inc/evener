package hub

import (
	"context"
	"fmt"
	"maps"
	"sync"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/execsupport/componentlog"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/plugins"
)

var (
	hubRosterWatch = func(ctx context.Context, roster *hubcore.Roster) error { return roster.Watch(ctx) }
	hubTicker      = func(d time.Duration) (<-chan time.Time, func()) {
		t := time.NewTicker(d)
		return t.C, t.Stop
	}
	hubSeedDefaults = func(ctx context.Context, mgr *plugins.Manager) error {
		_, err := mgr.SeedDefaultMarketplaces(ctx)
		return err
	}
	hubPluginGC           = func(ctx context.Context, mgr *plugins.Manager) ([]string, error) { return mgr.Gc(ctx) }
	hubStartUpgradeDaemon = func(ctx context.Context, mgr *plugins.Manager, interval time.Duration) {
		startPluginAutoUpgradeDaemon(ctx, mgr, interval)
	}
	hubResolveProjectMapInputs = func(cache *hubcore.ProjectMapCache, inputs hubcore.ProjectMapInputs) map[string]identifier.Project {
		return cache.ResolveProjectMapInputs(inputs)
	}
	// Every background path below runs on web.cfg.PluginManager — the one wired
	// Manager the server's plugin surfaces also use — so the store they
	// maintain is the store the server serves (#1780). A Manager minted here
	// over plugins.DefaultRoot() would be a different root whenever the caller
	// pointed cfg.PluginRoot inside a sandbox/test temp root.
	hubStartUpgrade = func(ctx context.Context, cfg Config, web *WebServer) {
		mgr := web.cfg.PluginManager
		hubStartUpgradeDaemon(ctx, mgr, cfg.PluginAutoUpgradeInterval)
	}
)

func refreshPastOnStatus(past *hubcore.PastIndex) func(...string) {
	return past.RefreshStatus
}

func watchHubRoster(ctx context.Context, roster *hubcore.Roster) {
	if ctx.Err() != nil {
		return
	}
	log := componentlog.New("hub")
	if err := hubRosterWatch(ctx, roster); err != nil && ctx.Err() == nil {
		log.Info(fmt.Sprintf("roster watch: %v", err))
	}
}

// historicalProjectDriftInterval bounds how long a moved or deleted non-live
// checkout can go unnoticed on an unchanged-revision wake, keeping 5 s ticks
// from probing historical session directories.
const historicalProjectDriftInterval = 60 * time.Second

// wakeRevisionGate remembers the last completed snapshot wake, so a wake
// on the same revision can skip the rebuild it would only repeat. Two
// contracts survive the skip: the roster broker confirms a disappeared row
// on its second publish, so it is asked to republish; and project identity,
// resolved from the filesystem, can move with no hub store changing, so live
// working directories are re-resolved on every unchanged-revision wake while
// historical non-live directories are re-resolved on
// historicalProjectDriftInterval. The navigation service keeps its own
// revision-keyed memo (ensureSnapshot): a change to what the revision must
// cover — drift probes, new inputs — applies to both. watchHubSnapshotWake
// owns the gate and runs its wakes one at a time, so it needs no lock of its
// own.
type wakeRevisionGate struct {
	last      navigationSourceRevision
	completed bool
	// Retained from the completed wake: project resolution inputs and their
	// expected answers, partitioned into strictly disjoint live and historical
	// tiers. Resolution reads working directories and carried live identities,
	// so the gate keeps that projection rather than every session row it came
	// from. Any path named by a live entry stays in the live tier — including
	// its entry in Dirs when a meta shares the path — so metas keep precedence
	// over carried live identities while backstop ticks never double-resolve a
	// live path.
	liveInputs          hubcore.ProjectMapInputs
	liveResolved        map[string]identifier.Project
	historicalInputs    hubcore.ProjectMapInputs
	historicalResolved  map[string]identifier.Project
	lastHistoricalCheck time.Time
	// now supplies the clock for historical drift backstop scheduling; nil
	// uses time.Now.
	now func() time.Time
}

func (g *wakeRevisionGate) timeNow() time.Time {
	if g.now != nil {
		return g.now()
	}
	return time.Now()
}

// partitionProjectMapInputs splits inputs and resolved into strictly disjoint
// live and historical tiers. A path named by any live entry stays in the live
// tier along with its entry in inputs.Dirs (if present) so metas keep
// precedence over carried live identities while the historical tier never
// repeats a live path.
func partitionProjectMapInputs(inputs hubcore.ProjectMapInputs, resolved map[string]identifier.Project) (
	liveInputs hubcore.ProjectMapInputs,
	liveResolved map[string]identifier.Project,
	historicalInputs hubcore.ProjectMapInputs,
	historicalResolved map[string]identifier.Project,
) {
	if len(inputs.Live) == 0 {
		return hubcore.ProjectMapInputs{}, nil, inputs, resolved
	}
	livePaths := make(map[string]struct{}, len(inputs.Live))
	for _, entry := range inputs.Live {
		if entry.WorkingDir != "" {
			livePaths[entry.WorkingDir] = struct{}{}
		}
	}
	liveInputs.Live = inputs.Live
	for _, dir := range inputs.Dirs {
		if _, isLive := livePaths[dir]; isLive {
			liveInputs.Dirs = append(liveInputs.Dirs, dir)
		} else {
			historicalInputs.Dirs = append(historicalInputs.Dirs, dir)
		}
	}
	if len(resolved) > 0 {
		liveResolved = make(map[string]identifier.Project, len(livePaths))
		historicalResolved = make(map[string]identifier.Project, max(len(resolved)-len(livePaths), 0))
		for path, project := range resolved {
			if _, isLive := livePaths[path]; isLive {
				liveResolved[path] = project
			} else {
				historicalResolved[path] = project
			}
		}
	}
	return liveInputs, liveResolved, historicalInputs, historicalResolved
}

// replay serves a wake whose revision matches the last completed one. It
// reports false — the wake must rebuild — when no completed wake is recorded,
// when a live session's project identity drifted, or when the historical
// backstop interval elapsed and a non-live directory's project identity
// drifted.
func (g *wakeRevisionGate) replay(rev navigationSourceRevision, web *WebServer) bool {
	if !g.completed || g.last != rev {
		return false
	}
	// Project identity is the one wake input that lives on the filesystem
	// rather than a hub store, so no change hook can bump for it. Re-resolve
	// live sessions every wake so a checkout moved under a running session
	// rebuilds immediately; defer historical non-live directories to the
	// slower backstop.
	if len(g.liveInputs.Dirs) > 0 || len(g.liveInputs.Live) > 0 {
		if !maps.Equal(hubResolveProjectMapInputs(web.cfg.ProjectMapCache, g.liveInputs), g.liveResolved) {
			return false
		}
	}
	now := g.timeNow()
	if now.Sub(g.lastHistoricalCheck) >= historicalProjectDriftInterval || now.Before(g.lastHistoricalCheck) {
		if len(g.historicalInputs.Dirs) > 0 {
			if !maps.Equal(hubResolveProjectMapInputs(web.cfg.ProjectMapCache, g.historicalInputs), g.historicalResolved) {
				return false
			}
		}
		g.lastHistoricalCheck = now
	}
	// The broker confirms a disappeared roster row on the publish after the
	// one that marked it missing, so a skipped wake still republishes.
	web.navigation.roster.Republish()
	return true
}

// complete records the revision a finished wake built from, with the state
// a same-revision wake replays. A change that lands while the wake runs
// leaves a mismatch on the next wake, which then rebuilds.
func (g *wakeRevisionGate) complete(rev navigationSourceRevision, snapshot navigationSnapshot) {
	g.last, g.completed = rev, true
	inputs := hubcore.ProjectMapInputsFor(snapshot.metas, snapshot.resolvedLive)
	g.liveInputs, g.liveResolved, g.historicalInputs, g.historicalResolved = partitionProjectMapInputs(inputs, snapshot.resolvedProjects)
	g.lastHistoricalCheck = g.timeNow()
}

// runHubAttention derives each live session's attention level and republishes
// the Manager roster from the same snapshot, then lets the attention watcher
// announce any transition. watchHubSnapshotWake is its one caller, so the
// initial derive and every tick or poke whose inputs changed publish the
// same snapshot; a wake on unchanged inputs replays the last completed
// wake instead of rebuilding it (see wakeRevisionGate).
func runHubAttention(ctx context.Context, web *WebServer, archive *hubcore.ArchiveStore, w *hubcore.AttentionWatcher, gate *wakeRevisionGate) {
	rev := (webNavigationSource{web: web}).Revision()
	if gate.replay(rev, web) {
		return
	}
	// Derive from the same remote-inclusive metas/live the navigation tree
	// uses: sessions on other hosts reach the hub only through the
	// remote-thread cache, so reading the roster alone left their
	// question/approval out of the broadcast (#2529).
	snapshot := web.navigationSnapshot(ctx)
	// The derive must read the decisions the reconcile left behind. A failed
	// reconcile or decisions read leaves the gate unsettled below, so the
	// next wake re-runs both.
	reconcileErr := unarchiveProjectsUsedSinceNewSessions(archive, snapshot)
	decisions, decisionsErr := archive.Decisions()
	// One sources pair serves both derives; it is the expensive half of a
	// derive, and this wake runs two.
	roots, meta := hubcore.NewAttentionSources(snapshot.metas)
	m, sum := hubDeriveNavigationAttention(roots, meta, snapshot.live, decisions)
	// Archiving clears human attention, not the Manager's live population.
	// Reuse top-level eligibility without an archive suppression decision.
	roster, _ := hubcore.DeriveAttentionFromRoots(roots, meta, snapshot.live, nil)
	web.navigation.roster.Publish(roster, rosterIdentities(snapshot))
	w.Tick(m, sum)
	if snapshot.ownershipErr != nil || reconcileErr != nil || decisionsErr != nil {
		// A degraded capture or failed archive work must not settle the
		// gate: the rows a failed ownership scan dropped, or the unarchive
		// a failed write never landed, would stay wrong until an unrelated
		// input changed. The next wake re-derives, as the ungated one did;
		// the publish above keeps the Manager usable meanwhile.
		return
	}
	gate.complete(rev, snapshot)
}

// rosterIdentities retains the workspace ref across thread/clear, when the
// live session ID changes but the caller's qualified workspace ref does not.
func rosterIdentities(snapshot navigationSnapshot) func(string) (rosterIdentity, bool) {
	identities := make(map[string]rosterIdentity, len(snapshot.live))
	for _, live := range snapshot.live {
		if live.SessionID == "" {
			continue
		}
		var ref string
		if live.SourceID == "" || live.SourceID == appwire.LocalSourceID {
			// The local source projects the probe's current ID as its thread ID.
			ref = appsource.LocalDaemonWorkspaceRef(appwire.LocalSourceID, live.Entry, live.SessionID)
		} else if live.ThreadID != "" {
			ref = (appwire.Ref{SourceID: live.SourceID, ThreadID: live.ThreadID}).String()
		}
		if ref != "" {
			instanceID := live.RosterInstanceID
			if instanceID == "" {
				instanceID = live.SessionID
			}
			identities[live.SessionID] = rosterIdentity{Ref: ref, InstanceID: instanceID}
		}
	}
	return func(id string) (rosterIdentity, bool) { identity, ok := identities[id]; return identity, ok }
}

// refreshHubMessageSearchOnce brings the message search index (S14) in step
// with the transcripts the past index lists, one pass. A refresh reads again
// only the transcripts that changed.
//
// Callers must run it every tick, never behind a gate on disk state. Refresh
// retries, on its next call, what it deferred or failed to read this one
// (recording a failure would freeze the loss), and several of those deferrals
// — a transcript whose sidecar this projection has never built, a contended
// lock, a paging race — leave no trace on disk that a gate could see. The
// failures are reported here and nowhere else: they name no remedial action a
// caller could take.
func refreshHubMessageSearchOnce(ctx context.Context, index *hubcore.MessageSearch, past *hubcore.PastIndex) {
	if index == nil || ctx.Err() != nil {
		return
	}
	log := componentlog.New("hub")
	failures, err := index.Refresh(ctx, messageSearchSessions(past.All()))
	for _, failure := range failures {
		log.Info(fmt.Sprintf("message search: session %s: %v", failure.SessionID, failure.Err))
	}
	if err != nil && ctx.Err() == nil {
		log.Info(fmt.Sprintf("message search: %v", err))
	}
}

// messageSearchSessions is every session the past index lists, with its
// transcript.
func messageSearchSessions(entries []hubcore.PastEntry) []hubcore.MessageSearchSession {
	sessions := make([]hubcore.MessageSearchSession, 0, len(entries))
	for _, entry := range entries {
		sessions = append(sessions, hubcore.MessageSearchSession{ID: entry.Row().ID, TranscriptPath: pastTranscriptPath(entry)})
	}
	return sessions
}

// startHubSnapshotWatchers starts the hub's periodic snapshot watchers on the
// one wake that serves all of them (#6422).
func startHubSnapshotWatchers(ctx context.Context, start func(func()), poke <-chan struct{}, archive *hubcore.ArchiveStore, web *WebServer) {
	if ctx.Err() != nil {
		return
	}
	start(func() { watchHubSnapshotWake(ctx, poke, archive, web) })
}

// watchHubSnapshotWake is the hub's one periodic snapshot wake. Before it,
// attention (which republishes the Manager roster) and notices each ran their
// own 5 s ticker, so an idle hub paid two independent derivations of the same
// state, and the notices' credential listing rebuilt the whole instance listing
// for every curated provider on every one of its ticks (#6422).
//
// Both halves keep the cadence they had, with one gate: the attention wake
// skips a tick whose navigation inputs are unchanged, because every input it
// reads — roster, past, archive, favorite, pin, remote cache — bumps the
// source revision on change, so an unchanged revision means the rebuild
// would publish what the last completed wake already published. Pokes always
// re-derive: every poke fires from a path that bumped that revision first.
// The notices are re-derived on the tick only. A poke is not a reason to
// re-read providers.toml under credMu, run the credential listing and list
// plugins: pokes fire on every roster change, remote-cache change and
// archive, favorite or pin decision, so pulsing notices on them would turn a
// fixed 5 s read into one read per event on a busy hub, which is more work
// than #6422 removed.
//
// The notices half runs on its own goroutine because its watcher owns the
// announced-set baseline it diffs against and does its own credential read;
// keeping that baseline single-owner is what makes the announcements
// well-ordered. Its wake is a coalesced pulse: a pulse that arrives while the
// previous derive still runs is dropped, which loses nothing, because the next
// tick re-derives from current state and announces whatever moved. The watcher
// is waited for before this returns, so a derive in flight cannot outlive the
// server and stores its callers close.
func watchHubSnapshotWake(ctx context.Context, poke <-chan struct{}, archive *hubcore.ArchiveStore, web *WebServer) {
	if ctx.Err() != nil {
		return
	}
	w := hubcore.NewAttentionWatcher(func(p appwire.AttentionChangedPayload) {
		web.appRPC.BroadcastAll(appwire.NotifyEvenerAttentionChanged, p)
	})
	ticks, stop := hubTicker(snapshotInterval)
	defer stop()
	noticeTicks := make(chan time.Time, 1)
	var notices sync.WaitGroup
	notices.Go(func() {
		web.notices.runNoticeWatcher(ctx, noticeTicks, web.notices.watchRead)
	})
	defer notices.Wait()
	gate := &wakeRevisionGate{}
	run := func() { runHubAttention(ctx, web, archive, w, gate) }
	pulseNotices := func() {
		select {
		case noticeTicks <- time.Time{}:
		default:
		}
	}
	run()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			run()
			pulseNotices()
		case <-poke:
			run()
		}
	}
}

// seedHubMarketplaces runs before the hub ever calls ListenAndServe (main.go
// binds hubListener but does not Serve it until well after this call), so no
// client could be connected when it runs — but it runs on web.cfg.PluginManager
// regardless: that Manager is wired to web's server, and a write no caller has
// to remember to pair with a broadcast is the point of OnStoreChanged (#1634),
// which only holds if nothing gets to stay a documented exception.
func seedHubMarketplaces(ctx context.Context, web *WebServer) {
	mgr := web.cfg.PluginManager
	if err := hubSeedDefaults(ctx, mgr); err != nil {
		hubLogFor(web.cfg).Info(fmt.Sprintf("warning: seeding default marketplaces: %v", err))
	}
}

func startHubPluginMaintenance(ctx context.Context, cfg Config, web *WebServer, startBackground func(func())) {
	if cfg.PluginAutoUpgrade {
		startBackground(func() { hubStartUpgrade(ctx, cfg, web) })
	}
	// Also runs before ListenAndServe (see seedHubMarketplaces), on the same
	// shared Manager for the same reason: Gc's own lockStore acquisition can run
	// migrateMarketplaceNames, which writes both store files finishing a
	// rename an earlier run left half done.
	gcMgr := web.cfg.PluginManager
	log := hubLogFor(web.cfg)
	if removed, err := hubPluginGC(ctx, gcMgr); err != nil {
		log.Info(fmt.Sprintf("plugin gc: %v", err))
	} else if len(removed) > 0 {
		log.Info(fmt.Sprintf("plugin gc: removed %d leftover marketplace clone(s)", len(removed)))
	}
}

// refreshHubRemoteThreads refreshes the web server's remote-thread cache on a
// ~30s ticker + poke. Capture and publish both go through web's own
// RemoteThreadCache — the walk reads its per-source generations at read time
// and the publish compares them under the publish lock — so the two can never
// disagree about which cache owns a registration.
func refreshHubRemoteThreads(ctx context.Context, poke <-chan struct{}, web *WebServer) {
	if ctx.Err() != nil {
		return
	}
	ticks, stop := hubTicker(30 * time.Second)
	defer stop()
	refresh := func() {
		refreshCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		// The walk captures each source's identity generation immediately
		// before it reads the source (refreshRemoteThreadSnapshot) and hands
		// the read-time capture to the publish, which compares it under the
		// publish lock: a source removed after its read — or removed and
		// re-added, which registers a strictly newer generation (the round-10
		// finding: the first registration's rows must not publish under the
		// re-added identity) — mismatches, while a host added mid-walk is
		// captured under the registration that owns its rows and still
		// appears on this tick.
		web.cfg.RemoteThreadCache.BeginWalk()
		snapshot := web.refreshRemoteThreadSnapshot(refreshCtx)
		web.cfg.RemoteThreadCache.Store(hubcore.RemoteThreadSnapshot{
			Threads:  snapshot.threads,
			Complete: snapshot.complete,
			Sources:  snapshot.sources,
		}, snapshot.sourceGenerations)
	}
	refresh()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			refresh()
		case <-poke:
			refresh()
		}
	}
}
