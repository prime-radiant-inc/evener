package hub

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/apptranscript"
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
	plugins          func(context.Context) (appwire.PluginListResponse, error)
	// pluginStamp names the installed-plugin registry's stat identity. The
	// plugin leg re-reads the plugin world only when that identity or an
	// installed directory's identity moves; the auth and host legs read live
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

	commitMu    sync.Mutex
	onCommitted func(noticeCommitted)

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
	n.onCommitted = fn
}

func (n *hubNotices) committed(change noticeCommitted) {
	n.commitMu.Lock()
	onCommitted := n.onCommitted
	n.commitMu.Unlock()
	if onCommitted != nil {
		onCommitted(change)
	}
}

// pluginGate caches the plugin leg's answer under the identity it was
// verified against: the registry file's stamp and each installed
// directory's walked file identity. stable says a derive confirmed the tree
// held still while the cached answer was read; an unstable walk is
// remembered only so the next read can verify against it, never served.
type pluginGate struct {
	stable  bool
	stamp   plugins.RegistryStamp
	dirs    []pluginDirStamp
	notices []appwire.HubNotice
}

// pluginEntryStamp is one filesystem entry's identity inside an installed
// plugin directory — file or directory: its path, mode, modification
// time, size, and the inode's change time. Validation parses these files
// and reads through these directories, so a component edited in place —
// which moves the file's own stat, not its directory's — changes the
// broken-plugin answer, and so does a permission change, which moves the
// mode while leaving time and size alone, and so does an ownership repair,
// which moves none of those and only the change time.
type pluginEntryStamp struct {
	path  string
	mode  os.FileMode
	mtime time.Time
	size  int64
	// ctime names the inode's change time the way the rest of the hub
	// names it (apptranscript.FileChangeIdentity): metadata mutations that
	// leave mode, mtime, and size alone — a chown repair, a hard link —
	// still change what validation reads.
	ctime string
}

// pluginDirStamp is one installed plugin directory's identity: the walk of
// every entry under it — files and directories — following symlinked
// directories the way validation reads them. A directory that cannot be
// walked reports ok=false, which never matches a stored ok=true, so a
// directory whose walk fails — missing, unreadable, holding a broken
// symlink — is never served from the gate.
type pluginDirStamp struct {
	path    string
	ok      bool
	entries []pluginEntryStamp
}

// pluginWalkDepth bounds the identity walk so a symlinked tree that cycles
// cannot recurse forever. Reaching the bound fails the walk: the prefix it
// saw is not the tree's identity, so a deeper tree validates on every read
// instead of caching on a truncated one.
const pluginWalkDepth = 16

// statPluginDir walks dir and returns its identity.
func statPluginDir(dir string) pluginDirStamp {
	var entries []pluginEntryStamp
	if err := walkPluginFiles(dir, 0, func(path string, info os.FileInfo) {
		entries = append(entries, pluginEntryStamp{path: path, mode: info.Mode(), mtime: info.ModTime(), size: info.Size(), ctime: apptranscript.FileChangeIdentity(info)})
	}); err != nil {
		return pluginDirStamp{path: dir}
	}
	return pluginDirStamp{path: dir, ok: true, entries: entries}
}

// walkPluginFiles visits every entry under dir — files and directories,
// directories before their contents — following symlinks to their targets
// the way validation reads them and visiting each level's entries in
// lexical order, so two walks of an unchanged tree produce equal
// sequences. A walk that cannot complete is an error: the identity it was
// building cannot be confirmed.
func walkPluginFiles(dir string, depth int, visit func(path string, info os.FileInfo)) error {
	if depth >= pluginWalkDepth {
		return fmt.Errorf("plugin identity walk exceeded depth %d at %s", pluginWalkDepth, dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		// The directory's own stat is part of the identity: validation
		// reads through it, so a directory losing or gaining search
		// permission changes the answer even while every file inside it
		// holds still.
		visit(path, info)
		if info.IsDir() {
			if err := walkPluginFiles(path, depth+1, visit); err != nil {
				return err
			}
		}
	}
	return nil
}

// pathsOf lists the walked directories' paths, in walk order.
func pathsOf(stamps []pluginDirStamp) []string {
	paths := make([]string, 0, len(stamps))
	for _, stamp := range stamps {
		paths = append(paths, stamp.path)
	}
	return paths
}

// dispatchNoticeCommitted is the one sink that turns a notice commit into the
// wire broadcasts: auth/updated first, so a providers pane refreshes a sign-in
// whose state changed, then notices/changed with the whole new list.
func dispatchNoticeCommitted(broadcaster hostNotificationBroadcaster, change noticeCommitted) {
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
	sort.Slice(notices, func(i, j int) bool { return notices[i].Subject < notices[j].Subject })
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

// pluginDirsWalked reports whether every directory's walk succeeded. A
// walk that fails is a constant identity — it compares equal to itself
// while the tree behind it changes — so it must never cache or gate: a
// plugin world the walk cannot see validates on every read.
func pluginDirsWalked(dirs []pluginDirStamp) bool {
	for _, dir := range dirs {
		if !dir.ok {
			return false
		}
	}
	return true
}

// samePluginDirs reports whether two directory identity lists describe the
// same trees, path for path and file for file.
func samePluginDirs(a, b []pluginDirStamp) bool {
	return len(a) == len(b) && slices.EqualFunc(a, b, func(x, y pluginDirStamp) bool {
		return x.path == y.path && x.ok == y.ok && slices.Equal(x.entries, y.entries)
	})
}

// pluginNotices names every installed plugin evener/plugin/list reports
// broken, in that list's order (plugin, then marketplace). The plugin world
// only file changes move, so a read whose registry stamp and walked directory
// identities match a verified answer returns it without the registry read
// and per-plugin validation the full derive pays. The verification is the
// discipline: the identity is read and the last-known directories walked
// before the derive, and the answer is cached only when the stamp and the
// walks held still across the derive — an edit that lands while validation
// is reading the files must not be pinned as the answer's identity.
func (n *hubNotices) pluginNotices(ctx context.Context) ([]appwire.HubNotice, error) {
	if n.plugins == nil {
		return nil, nil
	}
	var stamp plugins.RegistryStamp
	var preWalk []pluginDirStamp
	if n.pluginStamp != nil {
		stamp = n.pluginStamp()
		preWalk = statPluginDirs(pathsOf(n.pluginGate.dirs))
		if n.pluginGate.stable && n.pluginGate.stamp == stamp && pluginDirsWalked(preWalk) && samePluginDirs(preWalk, n.pluginGate.dirs) {
			return n.pluginGate.notices, nil
		}
	}
	list, err := n.plugins(ctx)
	if err != nil {
		return nil, err
	}
	var notices []appwire.HubNotice
	var paths []string
	for _, plugin := range list.Plugins {
		paths = append(paths, plugin.InstallPath)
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
	// An unstable walk is remembered without its answer, so the next read
	// verifies against it; a stable one caches the answer it was derived
	// with. The registry stamp is read again so an install landing during
	// the derive is caught the same way an edit is.
	postWalk := statPluginDirs(paths)
	if n.pluginStamp() == stamp && pluginDirsWalked(preWalk) && pluginDirsWalked(postWalk) && samePluginDirs(preWalk, postWalk) {
		n.pluginGate = pluginGate{stable: true, stamp: stamp, dirs: postWalk, notices: notices}
	} else {
		n.pluginGate = pluginGate{stamp: stamp, dirs: postWalk}
	}
	return notices, nil
}

// statPluginDirs walks each installed plugin directory, in the order the
// paths are listed.
func statPluginDirs(paths []string) []pluginDirStamp {
	dirs := make([]pluginDirStamp, 0, len(paths))
	for _, path := range paths {
		dirs = append(dirs, statPluginDir(path))
	}
	return dirs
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
