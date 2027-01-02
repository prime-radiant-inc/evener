package hub

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	agentplugin "primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hosts"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/plugins"
)

// snapshotInterval is how often the hub re-derives the periodic snapshots it
// announces changes to that it did not cause: the notices (an access token that
// expired with no refresh token, a refresh the issuer rejected, a plugin
// directory that went missing) and each live session's attention level, which
// the same wake publishes (#6422). Both were 5 seconds as separate tickers;
// they are one wake and one cadence now.
const snapshotInterval = 5 * time.Second

// hubNotices derives the Board's notices (S11, spec 7.1): hub-level problems
// that block sessions. It reads the answers the phone's fallback reads, so a
// notice and the screen its action opens agree: the evener/auth/list rows, the
// navigation manifest's sources, and the evener/plugin/list rows.
type hubNotices struct {
	refreshProviders func() bool
	auth             func() (appwire.AuthListResponse, error)
	plugins          func(context.Context) ([]plugins.ListItem, error)
	// pluginStamp names the installed-plugin registry's stat identity. The
	// plugin leg re-reads the plugin world only when that identity or
	// validation's recorded read set moves; the auth and host legs read live
	// state and stay fresh on every read.
	pluginStamp func() plugins.RegistryStamp
	sources     *appsource.Registry
	roster      *hubcore.Roster
	remote      *hubcore.RemoteThreadCache

	// flights runs one derive at a time: a read that arrives while another
	// derive is running joins it and returns the same answer, so only one
	// derive runs at a time and no slower, staler derive can overwrite a
	// newer one in last. last is written and read only inside the running
	// derive, so it needs no lock of its own.
	flights singleflight.Group
	last    []appwire.HubNotice

	commitMu sync.Mutex
	hook     hubcore.CommitHook[noticeCommitted]

	// pluginGate holds the plugin leg's last answer and the identity it was
	// derived under. Derives run one at a time (see read), so the gate needs
	// no lock of its own.
	pluginGate pluginGate
}

// noticeCommitted is one derived-state change the sweep observed: the notice
// list moved, and/or the set of providers needing sign-in moved. Both flags
// ride one event so the sink broadcasts auth/updated before notices/changed,
// the order the watcher has always used.
type noticeCommitted struct {
	AuthChanged    bool
	NoticesChanged bool
	Notices        []appwire.HubNotice
}

// OnCommitted registers the notices owner's one post-commit sink. It runs when
// a sweep observes a derived-state change, so neither the server-lifetime
// watcher nor the startup provider observation broadcasts by itself.
func (n *hubNotices) OnCommitted(fn func(noticeCommitted)) {
	if n == nil {
		return
	}
	n.commitMu.Lock()
	defer n.commitMu.Unlock()
	n.hook.OnCommitted(fn)
}

func (n *hubNotices) committed(change noticeCommitted) {
	n.commitMu.Lock()
	n.hook.FireOutside(true, n.commitMu.Unlock, change)
}

// pluginGate caches the plugin leg's answer under the identity validation
// verified it against: the registry file's stamp and the recorded read set of
// every path validation consulted, including failed stats and paths outside
// the install directory. stable says a derive verified that read set held
// still after validation; an unverified answer is never cached.
type pluginGate struct {
	stable  bool
	stamp   plugins.RegistryStamp
	reads   []pluginEntryStamp
	notices []appwire.HubNotice
}

// pluginEntryStamp is the shared stat identity the plugin loader records and
// the notices gate compares.
type pluginEntryStamp = agentplugin.ReadStamp

// dispatchNoticeCommitted is the one sink that turns a notice commit into the
// wire broadcasts: auth/updated first, so a providers pane refreshes a sign-in
// whose state changed, then notices/changed with the whole new list.
func dispatchNoticeCommitted(broadcaster hosts.NotificationBroadcaster, change noticeCommitted) {
	if change.AuthChanged {
		broadcaster.BroadcastAll(appwire.NotifyEvenerAuthUpdated, appwire.EvenerAuthUpdatedParams{})
	}
	if change.NoticesChanged {
		broadcaster.BroadcastAll(appwire.NotifyEvenerNoticesChanged, appwire.NoticesListResponse{Notices: change.Notices})
	}
}

// read is the hub's notices now, as both evener/notices/list and the watcher
// report them. A kind whose read failed keeps the notices the last read gave
// for it: a failed read is no news, so neither a client that asks during a
// transient failure nor the watcher is told a problem resolved when it was
// only unreadable.
//
// The single-flight group runs one derive at a time: a read that arrives
// while another derive is running joins it and returns the same fresh
// answer, instead of queueing its own full derive behind the running one —
// the evener/notices/list RPC never waits for two derives when the
// watcher's pulse is mid-flight. Because only one derive runs at a time, no
// slower, staler derive can overwrite a newer one in last, and last and the
// plugin gate are written only inside a flight.
func (n *hubNotices) read(ctx context.Context) []appwire.HubNotice {
	// The derive runs detached from any one reader's cancellation: the
	// flight is shared, so a dying request's context must not fail the
	// answer the watcher's pulse joined.
	answer, _, _ := n.flights.Do("notices", func() (any, error) {
		return n.deriveMerged(context.WithoutCancel(ctx))
	})
	return answer.([]appwire.HubNotice)
}

// errDerivePanicked marks a derive that was contained instead of crashing
// its readers.
var errDerivePanicked = errors.New("notices derive panicked")

// deriveMerged runs one derive and merges it into last. A panic in the derive
// is contained here: singleflight re-throws a leader's panic into every
// joined reader — including the watcher goroutine, which has no recover —
// so an uncontained panic would take the whole hub down where the old
// per-request recover only dropped one connection. The contained flight
// answers with the last announced list instead.
func (n *hubNotices) deriveMerged(ctx context.Context) (merged []appwire.HubNotice, err error) {
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "warning: %v: %v\n", errDerivePanicked, r)
			merged, err = n.last, errDerivePanicked
		}
	}()
	next, failed := n.derive(ctx)
	n.last = keepFailedNotices(next, n.last, failed)
	return n.last, nil
}

// derive returns the notices the hub can read now, sign-ins first, then hosts,
// then plugins. A kind whose read failed is named in failed, so read can keep
// that kind's last notices instead of reporting them resolved.
func (n *hubNotices) derive(ctx context.Context) (notices []appwire.HubNotice, failed map[string]bool) {
	notices = []appwire.HubNotice{}
	failed = map[string]bool{}
	signIns, err := n.signInNotices()
	if err != nil {
		failed[appwire.NoticeKindSignInRequired] = true
	}
	notices = append(notices, signIns...)
	notices = append(notices, n.hostNotices()...)
	plugins, err := n.pluginNotices(ctx)
	if err != nil {
		failed[appwire.NoticeKindPluginBroken] = true
	}
	return append(notices, plugins...), failed
}

// signInNotices names every provider instance whose evener/auth/list row says
// it needs signing in again, with the live sessions whose current model runs
// on it.
func (n *hubNotices) signInNotices() ([]appwire.HubNotice, error) {
	if n.auth == nil {
		return nil, nil
	}
	list, err := n.auth()
	if err != nil {
		return nil, err
	}
	var sessions map[string]int
	var notices []appwire.HubNotice
	for _, provider := range list.Providers {
		if !provider.NeedsLogin {
			continue
		}
		if sessions == nil {
			sessions = n.liveSessionsByProfile()
		}
		notices = append(notices, appwire.HubNotice{
			ID:               appwire.NoticeKindSignInRequired + ":" + provider.Provider,
			Kind:             appwire.NoticeKindSignInRequired,
			Subject:          provider.Provider,
			AffectedSessions: sessions[provider.Provider],
		})
	}
	slices.SortFunc(notices, func(a, b appwire.HubNotice) int { return cmp.Compare(a.Subject, b.Subject) })
	return notices, nil
}

// liveSessionsByProfile counts this hub's live top-level sessions by the
// provider instance their current model runs on. A crashed session's process
// is gone, so it runs on nothing.
func (n *hubNotices) liveSessionsByProfile() map[string]int {
	counts := map[string]int{}
	if n.roster == nil {
		return counts
	}
	for _, entry := range n.roster.List() {
		if entry.Crashed || entry.SessionID == "" || entry.Profile == "" {
			continue
		}
		counts[entry.Profile]++
	}
	return counts
}

// hostNotices names every registered host that is offline, as the navigation
// manifest's sources report it, with its sessions that were live when the hub
// last reached it.
func (n *hubNotices) hostNotices() []appwire.HubNotice {
	if n.sources == nil {
		return nil
	}
	var sessions map[string]int
	var notices []appwire.HubNotice
	for _, source := range n.sources.All() {
		if source.ID() == appwire.LocalSourceID || sourceIsOnline(source) {
			continue
		}
		if sessions == nil {
			sessions = n.lastSeenLiveSessionsBySource()
		}
		notices = append(notices, appwire.HubNotice{
			ID:               appwire.NoticeKindHostOffline + ":" + source.ID(),
			Kind:             appwire.NoticeKindHostOffline,
			Subject:          source.ID(),
			AffectedSessions: sessions[source.ID()],
		})
	}
	return notices
}

// lastSeenLiveSessionsBySource counts each remote source's top-level rows that
// were live in the hub's last remote snapshot: an offline host keeps its
// last-known rows there.
func (n *hubNotices) lastSeenLiveSessionsBySource() map[string]int {
	counts := map[string]int{}
	if n.remote == nil {
		return counts
	}
	for _, thread := range n.remote.Snapshot().Threads {
		if thread.Evener.Kind == "subagent" || !appThreadTreeLive(thread) {
			continue
		}
		counts[thread.Source]++
	}
	return counts
}

// pluginReadStampsMatch reports whether every recorded stamp still matches a
// fresh stat of its path: existing files move on content, permission, or
// metadata changes, and failed stats move between error classes or on
// recovery. An empty identity matches.
func pluginReadStampsMatch(stamps []pluginEntryStamp) bool {
	for _, stamp := range stamps {
		info, err := os.Stat(stamp.Path)
		if agentplugin.NewReadStamp(stamp.Path, info, err) != stamp {
			return false
		}
	}
	return true
}

// pluginReadStamps flattens the validation read sets the listed plugins
// carry into one path-ordered identity: every path validation consulted and
// the stat it recorded at read time. Shared paths across plugins appear once.
func pluginReadStamps(items []plugins.ListItem) []pluginEntryStamp {
	seen := map[string]bool{}
	var out []pluginEntryStamp
	for _, item := range items {
		for _, read := range item.ReadSet {
			if seen[read.Path] {
				continue
			}
			seen[read.Path] = true
			out = append(out, read)
		}
	}
	slices.SortFunc(out, func(a, b pluginEntryStamp) int { return cmp.Compare(a.Path, b.Path) })
	return out
}

// pluginNotices names every installed plugin evener/plugin/list reports
// broken, in that list's order (plugin, then marketplace). The plugin world
// only file changes move, so a read whose registry stamp and recorded
// validation read-set identity match fresh stats returns the cached answer
// without the registry read and per-plugin validation the full derive pays.
// After a derive the recorded read set is re-statted before the answer is
// cached, so an edit landing while validation reads the files is not pinned
// as the answer's identity.
func (n *hubNotices) pluginNotices(ctx context.Context) ([]appwire.HubNotice, error) {
	if n.plugins == nil {
		return nil, nil
	}
	var stamp plugins.RegistryStamp
	if n.pluginStamp != nil {
		stamp = n.pluginStamp()
		if n.pluginGate.stable && n.pluginGate.stamp == stamp && pluginReadStampsMatch(n.pluginGate.reads) {
			return n.pluginGate.notices, nil
		}
	}
	items, err := n.plugins(ctx)
	if err != nil {
		return nil, err
	}
	var notices []appwire.HubNotice
	for _, plugin := range items {
		if !plugin.Broken {
			continue
		}
		notices = append(notices, appwire.HubNotice{
			ID:          appwire.NoticeKindPluginBroken + ":" + plugin.Plugin + "@" + plugin.Marketplace,
			Kind:        appwire.NoticeKindPluginBroken,
			Subject:     plugin.Plugin,
			Marketplace: plugin.Marketplace,
		})
	}
	if n.pluginStamp == nil {
		return notices, nil
	}
	recorded := pluginReadStamps(items)
	if n.pluginStamp() == stamp && pluginReadStampsMatch(recorded) {
		n.pluginGate = pluginGate{stable: true, stamp: stamp, reads: recorded, notices: notices}
	} else {
		n.pluginGate = pluginGate{}
	}
	return notices, nil
}

func registerNoticesHandler(server *appserver.Server, notices *hubNotices) {
	// The notices owner owns the post-commit notification (#6224): a sweep that
	// observed a derived-state change broadcasts through this one sink.
	notices.OnCommitted(func(change noticeCommitted) {
		dispatchNoticeCommitted(server, change)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerNoticesList, func(ctx context.Context, _ appwire.EmptyParams) (appwire.NoticesListResponse, error) {
		return appwire.NoticesListResponse{Notices: notices.read(ctx)}, nil
	})
}

// runNoticeWatcher announces every change in the hub's notices: on each tick it
// reads them again and, when they differ from the last announced set, commits
// the new list through the owner's sink (which broadcasts
// evener/notices/changed). When the sign-in notices change the event also asks
// the sink to broadcast the no-data evener/auth/updated first, so a providers
// pane refreshes a sign-in whose state changed with no write through this hub.
func (n *hubNotices) runNoticeWatcher(ctx context.Context, ticks <-chan time.Time, read func(context.Context) []appwire.HubNotice) {
	announced := read(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			next := read(ctx)
			if slices.Equal(next, announced) {
				continue
			}
			authChanged := !slices.Equal(signInSubjects(next), signInSubjects(announced))
			announced = next
			n.committed(noticeCommitted{AuthChanged: authChanged, NoticesChanged: true, Notices: next})
		}
	}
}

// keepFailedNotices puts back, for each kind whose read failed, the notices of
// that kind the last announcement carried, in the derivation's kind order.
func keepFailedNotices(next, last []appwire.HubNotice, failed map[string]bool) []appwire.HubNotice {
	if len(failed) == 0 {
		return next
	}
	merged := []appwire.HubNotice{}
	for _, kind := range []string{appwire.NoticeKindSignInRequired, appwire.NoticeKindHostOffline, appwire.NoticeKindPluginBroken} {
		from := next
		if failed[kind] {
			from = last
		}
		for _, notice := range from {
			if notice.Kind == kind {
				merged = append(merged, notice)
			}
		}
	}
	return merged
}

// signInSubjects is the provider instances the sign-in notices name.
func signInSubjects(notices []appwire.HubNotice) []string {
	var subjects []string
	for _, notice := range notices {
		if notice.Kind == appwire.NoticeKindSignInRequired {
			subjects = append(subjects, notice.Subject)
		}
	}
	return subjects
}

// watchRead observes user provider edits on the existing server-lifetime notice
// watcher, including while no browser is subscribed or the file cannot load.
// The observation commits an auth change through the owner's sink; the read
// itself is returned for the caller's announcement.
func (n *hubNotices) watchRead(ctx context.Context) []appwire.HubNotice {
	if n.refreshProviders != nil && n.refreshProviders() {
		n.committed(noticeCommitted{AuthChanged: true})
	}
	return n.read(ctx)
}
