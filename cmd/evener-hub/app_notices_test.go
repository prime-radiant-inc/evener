package hub

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	authopenai "primeradiant.com/evener/auth/openai"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/testperm"
	"primeradiant.com/evener/internal/plugins"
)

// The notices name what blocks sessions (S11, spec 7.1): a provider instance
// that needs signing in again, with this hub's live sessions whose current
// model runs on it; a host that is offline, with its sessions that were live
// when last reached; and a broken plugin, with no count. Sign-ins come first,
// then hosts, then plugins, as the phone lists them.
func TestHubNoticesNameWhatBlocksSessions(t *testing.T) {
	roster := hubcore.NewRosterWithEntries(
		hubcore.LiveEntry{PID: 1, SessionID: "s1", Status: appwire.ThreadStatusIdle, Profile: "codex-jesse-fsck.com"},
		hubcore.LiveEntry{PID: 2, SessionID: "s2", Status: appwire.ThreadStatusActive, Profile: "codex-jesse-fsck.com"},
		// A crashed session's process is gone, so it runs on nothing.
		hubcore.LiveEntry{PID: 3, SessionID: "s3", Status: appwire.ThreadStatusActive, Profile: "codex-jesse-fsck.com", Crashed: true},
		hubcore.LiveEntry{PID: 4, SessionID: "s4", Status: appwire.ThreadStatusIdle, Profile: "lunaroute"},
	)
	sources := appsource.NewRegistry()
	sources.Add(&offlineStubSource{scriptedAppSource: &scriptedAppSource{id: "paradise-park"}, online: false})
	sources.Add(&offlineStubSource{scriptedAppSource: &scriptedAppSource{id: "m4"}, online: true})
	remote := &hubcore.RemoteThreadCache{}
	remote.Store(remoteThreadSnapshotForTest([]appwire.Thread{
		remoteNoticeThread("paradise-park", "p1", appwire.ThreadStatusIdle, ""),
		remoteNoticeThread("paradise-park", "p2", appwire.ThreadStatusActive, ""),
		// A subagent is summarized on its coordinator; an ended session is not
		// blocked by anything.
		remoteNoticeThread("paradise-park", "p3", appwire.ThreadStatusActive, "subagent"),
		remoteNoticeThread("paradise-park", "p4", appwire.ThreadStatusClosed, ""),
		remoteNoticeThread("m4", "m1", appwire.ThreadStatusActive, ""),
	}, true), nil)
	notices := &hubNotices{
		auth: func() (appwire.AuthListResponse, error) {
			return appwire.AuthListResponse{Providers: []appwire.AuthStatusResponse{
				{Provider: "lunaroute", SignedIn: true},
				{Provider: "codex-jesse-fsck.com", NeedsLogin: true},
			}}, nil
		},
		plugins: func(context.Context) (appwire.PluginListResponse, error) {
			return appwire.PluginListResponse{Plugins: []appwire.PluginEntry{
				{Plugin: "go", Marketplace: "acme"},
				{Plugin: "superpowers", Marketplace: "obra", Broken: true},
			}}, nil
		},
		sources: sources,
		roster:  roster,
		remote:  remote,
	}

	got, failed := notices.derive(context.Background())
	want := []appwire.HubNotice{
		{ID: "signInRequired:codex-jesse-fsck.com", Kind: appwire.NoticeKindSignInRequired, Subject: "codex-jesse-fsck.com", AffectedSessions: 2},
		{ID: "hostOffline:paradise-park", Kind: appwire.NoticeKindHostOffline, Subject: "paradise-park", AffectedSessions: 2},
		{ID: "pluginBroken:superpowers@obra", Kind: appwire.NoticeKindPluginBroken, Subject: "superpowers", Marketplace: "obra"},
	}
	if !reflect.DeepEqual(got, want) || len(failed) != 0 {
		t.Fatalf("notices = %+v (failed %v), want %+v", got, failed, want)
	}
}

func remoteNoticeThread(source, id, status, kind string) appwire.Thread {
	return appwire.Thread{
		ID: id, SessionID: id, Source: source,
		Status: appwire.ThreadStatus{Type: status},
		Evener: appwire.EvenerThread{Ref: source + ":" + id, Kind: kind},
	}
}

// With nothing wrong there are no notices, and the list is empty rather than
// null, so a client can render it as it comes.
func TestHubNoticesAreEmptyWhenNothingIsWrong(t *testing.T) {
	got, _ := (&hubNotices{}).derive(context.Background())
	if got == nil || len(got) != 0 {
		t.Fatalf("notices = %#v, want an empty list", got)
	}
}

// The sign-in and plugin notices come from the controllers that answer
// evener/auth/list and evener/plugin/list, so a notice and the screen its
// action opens always agree: an OAuth record whose access token expired with
// no usable refresh token needs signing in again (#2483), and a plugin whose
// install directory is gone is broken.
func TestHubNoticesReadTheAuthAndPluginControllers(t *testing.T) {
	now := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
	auth := newHubAuthController(map[string]string{"OPENAI_API_KEY": ""})
	auth.stateDir = t.TempDir()
	attachTestRegistry(t, auth)
	auth.now = func() time.Time { return now }
	if err := authopenai.SaveAuth(auth.stateDir, "openai-codex", authopenai.AuthRecord{
		Version: 1, Provider: "openai", Source: authopenai.AuthSourceOAuth,
		ObtainedAt: now.Add(-2 * time.Hour), TokenType: "Bearer", AccessToken: "stored-access-token",
		RefreshToken: "   ", Expiry: now.Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	pluginRoot := t.TempDir()
	if err := plugins.SaveRegistry(filepath.Join(pluginRoot, "installed_plugins.json"), plugins.Registry{
		Plugins: map[string][]plugins.InstallEntry{
			"superpowers@obra": {{
				InstallPath: filepath.Join(pluginRoot, "gone"), Version: "1.0.0", Enabled: true,
				Source: plugins.Source{Kind: plugins.SourceDirectory, Path: filepath.Join(pluginRoot, "gone")},
			}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	pluginsController := &hubPluginsController{mgr: plugins.NewManager(pluginRoot)}
	notices := &hubNotices{
		auth:    func() (appwire.AuthListResponse, error) { return auth.List(appwire.EmptyParams{}) },
		plugins: pluginsController.ListPlugins,
	}

	got, failed := notices.derive(context.Background())
	want := []appwire.HubNotice{
		{ID: "signInRequired:openai-codex", Kind: appwire.NoticeKindSignInRequired, Subject: "openai-codex"},
		{ID: "pluginBroken:superpowers@obra", Kind: appwire.NoticeKindPluginBroken, Subject: "superpowers", Marketplace: "obra"},
	}
	if !reflect.DeepEqual(got, want) || len(failed) != 0 {
		t.Fatalf("notices = %+v (failed %v), want %+v", got, failed, want)
	}
}

// The watcher announces each change once, with the whole new list: a notice
// appearing, its count moving, and it clearing. A tick that finds the same
// notices announces nothing. Only a change in which providers need signing in
// also broadcasts the no-data evener/auth/updated, so a providers pane
// refreshes; a count moving does not.
func TestNoticeWatcherAnnouncesEachChangeOnce(t *testing.T) {
	signIn := func(count int) appwire.HubNotice {
		return appwire.HubNotice{ID: "signInRequired:codex", Kind: appwire.NoticeKindSignInRequired, Subject: "codex", AffectedSessions: count}
	}
	steps := [][]appwire.HubNotice{
		{},          // the baseline, taken before the first tick
		{},          // unchanged: nothing announced
		{signIn(1)}, // a sign-in needed: auth updated, then notices
		{signIn(1)}, // unchanged
		{signIn(3)}, // the count moved: notices only
		{},          // resolved: auth updated, then notices
	}
	derived := make(chan []appwire.HubNotice, len(steps))
	for _, step := range steps {
		derived <- step
	}
	read := func(context.Context) []appwire.HubNotice { return <-derived }
	broadcaster := newRecordingBroadcaster()
	notices := &hubNotices{}
	notices.OnCommitted(func(change noticeCommitted) { dispatchNoticeCommitted(broadcaster, change) })
	ticks := make(chan time.Time)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		notices.runNoticeWatcher(ctx, ticks, read)
		close(done)
	}()
	for range steps[1:] {
		ticks <- time.Time{}
	}
	// The watcher handles a tick before it can see the cancel, and done
	// closes only once it has returned, so every broadcast is in by then.
	cancel()
	<-done

	want := []recordedBroadcast{
		{method: appwire.NotifyEvenerAuthUpdated, params: appwire.EvenerAuthUpdatedParams{}},
		{method: appwire.NotifyEvenerNoticesChanged, params: appwire.NoticesListResponse{Notices: []appwire.HubNotice{signIn(1)}}},
		{method: appwire.NotifyEvenerNoticesChanged, params: appwire.NoticesListResponse{Notices: []appwire.HubNotice{signIn(3)}}},
		{method: appwire.NotifyEvenerAuthUpdated, params: appwire.EvenerAuthUpdatedParams{}},
		{method: appwire.NotifyEvenerNoticesChanged, params: appwire.NoticesListResponse{Notices: []appwire.HubNotice{}}},
	}
	if got := broadcaster.broadcasts(); !reflect.DeepEqual(got, want) {
		t.Fatalf("broadcasts = %+v, want %+v", got, want)
	}
}

// A read that fails is no news: the kind whose read failed keeps the notices
// the last read gave, for evener/notices/list and the watcher alike, so a
// transient failure never reports a problem resolved and then new again.
func TestHubNoticesKeepAFailedKindsLastNotices(t *testing.T) {
	sources := appsource.NewRegistry()
	host := &offlineStubSource{scriptedAppSource: &scriptedAppSource{id: "paradise-park"}, online: true}
	sources.Add(host)
	var authErr error
	notices := &hubNotices{
		auth: func() (appwire.AuthListResponse, error) {
			return appwire.AuthListResponse{Providers: []appwire.AuthStatusResponse{{Provider: "codex", NeedsLogin: true}}}, authErr
		},
		sources: sources,
	}
	signIn := appwire.HubNotice{ID: "signInRequired:codex", Kind: appwire.NoticeKindSignInRequired, Subject: "codex"}
	offline := appwire.HubNotice{ID: "hostOffline:paradise-park", Kind: appwire.NoticeKindHostOffline, Subject: "paradise-park"}
	if got := notices.read(context.Background()); !reflect.DeepEqual(got, []appwire.HubNotice{signIn}) {
		t.Fatalf("first read = %+v, want the sign-in", got)
	}
	// The auth read fails and the host goes offline in the same read.
	authErr = errors.New("credentials unreadable")
	host.online = false
	if got := notices.read(context.Background()); !reflect.DeepEqual(got, []appwire.HubNotice{signIn, offline}) {
		t.Fatalf("read with a failed auth read = %+v, want the sign-in kept beside the new host notice", got)
	}
}

// A kind that fails to read is left out of evener/notices/list's answer rather
// than failing the whole read: the other kinds still show.
func TestHubNoticesLeaveOutAKindThatFailsToRead(t *testing.T) {
	sources := appsource.NewRegistry()
	sources.Add(&offlineStubSource{scriptedAppSource: &scriptedAppSource{id: "paradise-park"}, online: false})
	notices := &hubNotices{
		auth: func() (appwire.AuthListResponse, error) {
			return appwire.AuthListResponse{}, errors.New("credentials unreadable")
		},
		plugins: func(context.Context) (appwire.PluginListResponse, error) {
			return appwire.PluginListResponse{}, errors.New("store unreadable")
		},
		sources: sources,
	}
	got, failed := notices.derive(context.Background())
	want := []appwire.HubNotice{{ID: "hostOffline:paradise-park", Kind: appwire.NoticeKindHostOffline, Subject: "paradise-park"}}
	wantFailed := map[string]bool{appwire.NoticeKindSignInRequired: true, appwire.NoticeKindPluginBroken: true}
	if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(failed, wantFailed) {
		t.Fatalf("notices = %+v failed = %v, want %+v failed %v", got, failed, want, wantFailed)
	}
}

// evener/notices/list answers over the wire with every notice the hub derives
// now.
func TestHubRPCNoticesListRoundTrip(t *testing.T) {
	sources := appsource.NewRegistry()
	sources.Add(&offlineStubSource{scriptedAppSource: &scriptedAppSource{id: "paradise-park"}, online: false})
	server := newHubAppServer(hubcore.WebConfig{}, sources)
	response, err := server.Router().Dispatch(context.Background(), appwire.Request{Method: appwire.MethodEvenerNoticesList})
	if err != nil {
		t.Fatalf("evener/notices/list: %v", err)
	}
	got, ok := response.(appwire.NoticesListResponse)
	want := []appwire.HubNotice{{ID: "hostOffline:paradise-park", Kind: appwire.NoticeKindHostOffline, Subject: "paradise-park"}}
	if !ok || !reflect.DeepEqual(got.Notices, want) {
		t.Fatalf("evener/notices/list = %#v, want %+v", response, want)
	}
}

// read must hold its lock across the whole derive-and-merge sequence, not
// just across the merge: a read that only locks to write n.last lets a
// slower, staler derive land after a faster, newer one finishes, overwriting
// it (RoboRev finding on PR 22). This pins the fix by proving a second read's
// own derive cannot even start until an earlier read has fully finished.
func TestHubNoticesReadJoinsAnInFlightDerive(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var derives atomic.Int32
	aAnswer := make(chan []appwire.HubNotice, 1)
	bAnswer := make(chan []appwire.HubNotice, 1)
	notices := &hubNotices{
		auth: func() (appwire.AuthListResponse, error) {
			if derives.Add(1) == 1 {
				close(entered)
				<-release
			}
			return appwire.AuthListResponse{Providers: []appwire.AuthStatusResponse{{Provider: "lunaroute", NeedsLogin: true}}}, nil
		},
	}

	go func() { aAnswer <- notices.read(context.Background()) }()
	<-entered

	go func() { bAnswer <- notices.read(context.Background()) }()
	// The second read must not enter its own derive while the first still runs
	// one: poll long enough that a missing join would have let it through.
	deadline := time.Now().Add(2 * time.Second)
	for {
		if got := derives.Load(); got > 1 {
			t.Fatal("a second read entered derive while an earlier read still held it")
		}
		if time.Now().After(deadline) {
			break
		}
		runtime.Gosched()
	}
	close(release)

	var a, b []appwire.HubNotice
	select {
	case a = <-aAnswer:
	case <-time.After(2 * time.Second):
		t.Fatal("first read never returned")
	}
	select {
	case b = <-bAnswer:
	case <-time.After(2 * time.Second):
		t.Fatal("second read never returned")
	}
	if got := derives.Load(); got != 1 {
		t.Fatalf("two concurrent reads ran %d derives, want 1 shared derive", got)
	}
	// Both reads answered from the same derive: each names the provider the
	// in-flight derive saw.
	for name, got := range map[string][]appwire.HubNotice{"first": a, "second": b} {
		if len(got) != 1 || got[0].Kind != appwire.NoticeKindSignInRequired || got[0].Subject != "lunaroute" {
			t.Fatalf("%s read = %+v, want the in-flight derive's sign-in notice", name, got)
		}
	}
}

// A read that arrives when no derive is running still derives fresh: the
// watcher's answer is never a stale cache line, and a read between pulses
// reports the hub's notices now.
func TestHubNoticesReadDerivesWhenNoDeriveIsInFlight(t *testing.T) {
	var derives atomic.Int32
	notices := &hubNotices{
		auth: func() (appwire.AuthListResponse, error) {
			derives.Add(1)
			return appwire.AuthListResponse{}, nil
		},
	}
	notices.read(context.Background())
	notices.read(context.Background())
	if got := derives.Load(); got != 2 {
		t.Fatalf("two idle reads ran %d derives, want 2 fresh derives", got)
	}
}

// The gate only skips the plugin derive once the plugin world has held
// still across a derive: the read that follows a change verifies the
// tree, and the read after that skips. The sign-in leg reads live state
// and derives on every read regardless.
func TestHubNoticesSkipThePluginDeriveWhileThePluginWorldIsUnchanged(t *testing.T) {
	installDir := t.TempDir()
	var authReads, pluginReads atomic.Int32
	stamp := plugins.RegistryStamp{Exists: true, ModTime: time.Unix(1, 0), Size: 10}
	notices := &hubNotices{
		auth: func() (appwire.AuthListResponse, error) {
			authReads.Add(1)
			return appwire.AuthListResponse{}, nil
		},
		plugins: func(context.Context) (appwire.PluginListResponse, error) {
			pluginReads.Add(1)
			return appwire.PluginListResponse{Plugins: []appwire.PluginEntry{{
				Plugin: "code-marketplace", Marketplace: "official", Broken: true, InstallPath: installDir,
			}}}, nil
		},
		pluginStamp: func() plugins.RegistryStamp { return stamp },
	}

	// The first read derives; the second verifies the tree held still across
	// a derive; the third skips the plugin leg.
	notices.read(context.Background())
	notices.read(context.Background())
	gated := notices.read(context.Background())
	if got := pluginReads.Load(); got != 2 {
		t.Fatalf("three reads of a stable plugin world ran %d plugin derives, want the first two only", got)
	}
	if got := authReads.Load(); got != 3 {
		t.Fatalf("the gated read ran %d auth reads, want 3: the sign-in leg stays live every read", got)
	}
	if len(gated) != 1 || gated[0].Kind != appwire.NoticeKindPluginBroken {
		t.Fatalf("gated read = %+v, want the cached broken-plugin notice", gated)
	}

	// The registry file moves on every install, uninstall, enable, or
	// upgrade while the installed tree stays exactly as it was — an
	// uninstall of a directory-source plugin leaves the source intact — so
	// this phase changes only the registry identity and must re-derive from
	// the verified cache.
	stamp = plugins.RegistryStamp{Exists: true, ModTime: time.Unix(2, 0), Size: 12}
	registryOnly := notices.read(context.Background())
	if got := pluginReads.Load(); got != 3 {
		t.Fatalf("a registry-only change ran %d plugin derives, want a re-derive from the verified cache", got)
	}
	if got := authReads.Load(); got != 4 {
		t.Fatalf("the registry-miss read ran %d auth reads, want 4", got)
	}
	if len(registryOnly) != 1 || registryOnly[0].Kind != appwire.NoticeKindPluginBroken {
		t.Fatalf("registry-miss read = %+v, want the re-derived broken-plugin notice", registryOnly)
	}

	// The registry-only read both re-derives and re-verifies in one read —
	// the tree held still across it — so the gate re-engages immediately.
	notices.read(context.Background())
	notices.read(context.Background())
	if got := pluginReads.Load(); got != 3 {
		t.Fatalf("reads after the registry change ran %d plugin derives, want the gate re-engaged with no further derives", got)
	}
	if got := authReads.Load(); got != 6 {
		t.Fatalf("six reads ran %d auth reads, want 6: every read derives the sign-in leg", got)
	}

	// A plugin directory that went missing is the case the notices exist to
	// name: the identity moved, so the plugin leg re-derives.
	if err := os.Remove(installDir); err != nil {
		t.Fatal(err)
	}
	missing := notices.read(context.Background())
	if got := pluginReads.Load(); got != 4 {
		t.Fatalf("a missing plugin directory ran %d plugin derives, want a re-derive after the identity moved", got)
	}
	if len(missing) != 1 || missing[0].Kind != appwire.NoticeKindPluginBroken {
		t.Fatalf("read after the directory went missing = %+v, want the re-derived broken-plugin notice", missing)
	}
}

// A plugin directory whose walk fails — missing, unreadable — never
// caches: a constantly failing walk compares equal to itself, so caching on
// it would mask whatever changed behind the failure. The missing
// directory's answer stays fresh because every read validates it, and the
// directory reappearing is just another read.
func TestHubNoticesReDeriveWhenAMissingPluginDirectoryReappears(t *testing.T) {
	installDir := t.TempDir()
	var pluginReads atomic.Int32
	stamp := plugins.RegistryStamp{Exists: true, ModTime: time.Unix(1, 0), Size: 10}
	notices := &hubNotices{
		plugins: func(context.Context) (appwire.PluginListResponse, error) {
			pluginReads.Add(1)
			return appwire.PluginListResponse{Plugins: []appwire.PluginEntry{{
				Plugin: "code-marketplace", Marketplace: "official", Broken: true, InstallPath: installDir,
			}}}, nil
		},
		pluginStamp: func() plugins.RegistryStamp { return stamp },
	}

	if err := os.Remove(installDir); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		notices.read(context.Background())
	}
	if got := pluginReads.Load(); got != 3 {
		t.Fatalf("a plugin directory the walk cannot see ran %d plugin derives over three reads, want one per read", got)
	}

	if err := os.Mkdir(installDir, 0o755); err != nil {
		t.Fatal(err)
	}
	notices.read(context.Background())
	if got := pluginReads.Load(); got != 4 {
		t.Fatalf("a reappearing plugin directory ran %d plugin derives, want a re-derive", got)
	}
}

// An edit that lands while the derive is reading the plugin's files —
// between validation's parse and the identity walk — must not be cached as
// the answer's identity: the gate verifies the tree held still across the
// derive before it skips, so the answer a later read serves reflects the
// edited tree, not the bytes the moving derive happened to read.
func TestHubNoticesDoNotCacheAnAnswerWhoseTreeMovedDuringTheDerive(t *testing.T) {
	installDir := t.TempDir()
	component := filepath.Join(installDir, "skill.md")
	if err := os.WriteFile(component, []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	var pluginReads atomic.Int32
	var editDuringNextDerive bool
	stamp := plugins.RegistryStamp{Exists: true, ModTime: time.Unix(1, 0), Size: 10}
	notices := &hubNotices{
		plugins: func(context.Context) (appwire.PluginListResponse, error) {
			pluginReads.Add(1)
			// The fixture models validation reading the file before the edit
			// lands: an emptied file is a broken plugin.
			data, _ := os.ReadFile(component)
			response := appwire.PluginListResponse{Plugins: []appwire.PluginEntry{{
				Plugin: "code-marketplace", Marketplace: "official", Broken: len(data) == 0, InstallPath: installDir,
			}}}
			if editDuringNextDerive {
				editDuringNextDerive = false
				// The edit lands after validation has read the old contents
				// and before the gate walks the tree: the derive's answer
				// describes the pre-edit file while the walk sees the
				// post-edit tree.
				if err := os.WriteFile(component, nil, 0o644); err != nil {
					t.Error(err)
				}
			}
			return response, nil
		},
		pluginStamp: func() plugins.RegistryStamp { return stamp },
	}

	// Two reads warm a verified cache over the pre-edit tree.
	notices.read(context.Background())
	notices.read(context.Background())
	if got := pluginReads.Load(); got != 2 {
		t.Fatalf("a stable plugin world ran %d plugin derives, want the first two only", got)
	}

	// The registry moves so the next read derives, and the edit lands during
	// that derive: its healthy answer describes the pre-edit file, and the
	// tree it would be stored under has already moved. The verified-cache
	// discipline stores the identity without the answer.
	stamp = plugins.RegistryStamp{Exists: true, ModTime: time.Unix(2, 0), Size: 12}
	editDuringNextDerive = true
	moving := notices.read(context.Background())
	if got := pluginReads.Load(); got != 3 {
		t.Fatalf("a registry change ran %d plugin derives, want the re-derive", got)
	}
	if len(moving) != 0 {
		t.Fatalf("the moving derive answered %+v, want the pre-edit healthy answer", moving)
	}

	// The read after the moving derive re-derives — the stored identity has
	// no answer — and, finding the tree still, caches the post-edit truth.
	verified := notices.read(context.Background())
	if got := pluginReads.Load(); got != 4 {
		t.Fatalf("the read after a tree that moved during the derive ran %d plugin derives, want a re-derive: a moving derive's answer is never cached", got)
	}
	if len(verified) != 1 || verified[0].Kind != appwire.NoticeKindPluginBroken {
		t.Fatalf("the re-derived answer = %+v, want the broken-plugin notice the edit made", verified)
	}

	// The verified answer serves from the cache and stays the post-edit
	// truth — the exact answer a shape that cached the moving derive's
	// pre-edit bytes under the post-edit identity would get wrong.
	cached := notices.read(context.Background())
	if got := pluginReads.Load(); got != 4 {
		t.Fatalf("a still tree ran %d plugin derives, want the gate re-engaged after the re-derive", got)
	}
	if len(cached) != 1 || cached[0].Kind != appwire.NoticeKindPluginBroken {
		t.Fatalf("the cached answer = %+v, want the broken-plugin notice the edit made", cached)
	}
}

// A symlinked component directory is read through by validation (its
// reads follow symlinks), so the gate's walk must follow it too: an edit to
// a file under the symlink's target is an edit to the plugin world.
func TestHubNoticesWalkThroughSymlinkedComponentDirectories(t *testing.T) {
	installDir := t.TempDir()
	shared := t.TempDir()
	if err := os.Symlink(shared, filepath.Join(installDir, "skills")); err != nil {
		t.Fatal(err)
	}
	component := filepath.Join(shared, "SKILL.md")
	if err := os.WriteFile(component, []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	var pluginReads atomic.Int32
	stamp := plugins.RegistryStamp{Exists: true, ModTime: time.Unix(1, 0), Size: 10}
	notices := &hubNotices{
		plugins: func(context.Context) (appwire.PluginListResponse, error) {
			pluginReads.Add(1)
			return appwire.PluginListResponse{Plugins: []appwire.PluginEntry{{
				Plugin: "code-marketplace", Marketplace: "official", Broken: true, InstallPath: installDir,
			}}}, nil
		},
		pluginStamp: func() plugins.RegistryStamp { return stamp },
	}

	notices.read(context.Background())
	notices.read(context.Background())
	if got := pluginReads.Load(); got != 2 {
		t.Fatalf("a stable symlinked plugin world ran %d plugin derives, want the first two only", got)
	}

	if err := os.WriteFile(component, []byte("a much longer body of text"), 0o644); err != nil {
		t.Fatal(err)
	}
	notices.read(context.Background())
	if got := pluginReads.Load(); got != 3 {
		t.Fatalf("an edit under a symlinked component directory ran %d plugin derives, want a re-derive", got)
	}
}

// A panicking derive must not take the hub down: singleflight re-throws a
// leader's panic into every joined reader, and the watcher goroutine that
// joins has no recover. The flight contains the panic and answers with the
// last announced list.
func TestHubNoticesReadSurvivesAPanickingDerive(t *testing.T) {
	var pluginReads atomic.Int32
	notices := &hubNotices{
		plugins: func(context.Context) (appwire.PluginListResponse, error) {
			if pluginReads.Add(1) == 1 {
				panic("fixture: the derive is buggy")
			}
			return appwire.PluginListResponse{}, nil
		},
	}

	// The containment writes its warning once; the expected error output is
	// captured and validated, never leaked into the test's own output.
	captured := captureHubStderr(t, func() {
		if got := notices.read(context.Background()); got != nil {
			t.Errorf("read during a panicking derive returned %+v, want the last announced list (nil here)", got)
		}
	})
	if !strings.Contains(captured, "notices derive panicked: fixture: the derive is buggy") {
		t.Fatalf("the contained panic warning = %q, want the panic named once", captured)
	}
	if got := notices.read(context.Background()); len(got) != 0 {
		t.Fatalf("read after a panicking derive returned %+v, want a clean recovery", got)
	}
	if got := pluginReads.Load(); got != 2 {
		t.Fatalf("the second read ran %d plugin derives, want the panic to fail exactly one", got)
	}
}

// A directory whose walk fails — missing, unreadable, holding a dangling
// symlink — must never become a stable identity: a constantly failing walk
// compares equal to itself while the tree behind it changes, so the gate
// would mask manifest edits behind a broken symlink forever. A walk that
// fails validates on every read instead.
func TestHubNoticesNeverCacheAPluginWorldTheWalkCannotSee(t *testing.T) {
	installDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(installDir, "skill.md"), []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(installDir, "nowhere"), filepath.Join(installDir, "dangling")); err != nil {
		t.Fatal(err)
	}
	var pluginReads atomic.Int32
	stamp := plugins.RegistryStamp{Exists: true, ModTime: time.Unix(1, 0), Size: 10}
	notices := &hubNotices{
		plugins: func(context.Context) (appwire.PluginListResponse, error) {
			pluginReads.Add(1)
			return appwire.PluginListResponse{Plugins: []appwire.PluginEntry{{
				Plugin: "code-marketplace", Marketplace: "official", Broken: true, InstallPath: installDir,
			}}}, nil
		},
		pluginStamp: func() plugins.RegistryStamp { return stamp },
	}

	for range 3 {
		notices.read(context.Background())
	}
	if got := pluginReads.Load(); got != 3 {
		t.Fatalf("a plugin world the walk cannot see ran %d plugin derives over three reads, want one per read: a failing walk never caches", got)
	}
}

// A tree deeper than the walk's symlink-loop bound is a walk that cannot
// finish: the walk saw only a prefix of the files validation reads, so
// treating that prefix as the tree's identity could pin a stale answer
// while the files beyond the bound change. Such a tree validates on every
// read, like one whose walk failed outright.
func TestHubNoticesNeverCacheAPluginTreeTheWalkCannotFinish(t *testing.T) {
	installDir := t.TempDir()
	deep := installDir
	for range pluginWalkDepth + 1 {
		deep = filepath.Join(deep, "d")
	}
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deep, "hooks.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	var pluginReads atomic.Int32
	stamp := plugins.RegistryStamp{Exists: true, ModTime: time.Unix(1, 0), Size: 10}
	notices := &hubNotices{
		plugins: func(context.Context) (appwire.PluginListResponse, error) {
			pluginReads.Add(1)
			return appwire.PluginListResponse{Plugins: []appwire.PluginEntry{{
				Plugin: "code-marketplace", Marketplace: "official", InstallPath: installDir,
			}}}, nil
		},
		pluginStamp: func() plugins.RegistryStamp { return stamp },
	}

	for range 3 {
		notices.read(context.Background())
	}
	if got := pluginReads.Load(); got != 3 {
		t.Fatalf("a tree deeper than the walk bound ran %d plugin derives over three reads, want one per read: a truncated walk never caches", got)
	}
}

// Validation opens the manifest and reads it; a permission change moves no
// mtime and no size, so the identity must carry the file mode: a manifest
// the hub user can no longer read changes the broken-plugin answer, and the
// cached answer must not survive it.
func TestHubNoticesReDeriveWhenAPluginsFilesChangeOnlyPermissions(t *testing.T) {
	installDir := t.TempDir()
	manifest := filepath.Join(installDir, "skill.md")
	if err := os.WriteFile(manifest, []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	var pluginReads atomic.Int32
	stamp := plugins.RegistryStamp{Exists: true, ModTime: time.Unix(1, 0), Size: 10}
	notices := &hubNotices{
		plugins: func(context.Context) (appwire.PluginListResponse, error) {
			pluginReads.Add(1)
			// The fixture models validation: a manifest the read cannot open
			// yields no bytes, and a manifest with no bytes is a broken plugin
			// — the open's outcome is the answer, not a failed read.
			data, _ := os.ReadFile(manifest)
			return appwire.PluginListResponse{Plugins: []appwire.PluginEntry{{
				Plugin: "code-marketplace", Marketplace: "official", Broken: len(data) == 0, InstallPath: installDir,
			}}}, nil
		},
		pluginStamp: func() plugins.RegistryStamp { return stamp },
	}

	// Two reads verify the healthy tree; the third reads the cache.
	notices.read(context.Background())
	notices.read(context.Background())
	if got := pluginReads.Load(); got != 2 {
		t.Fatalf("a stable healthy plugin world ran %d plugin derives, want the first two only", got)
	}
	// The answer this phase asserts depends on the mode actually denying the
	// read; a host that reads through mode-0000 (root, CAP_DAC_OVERRIDE) would
	// take a branch this test never models, so probe enforcement first.
	testperm.RequireUnreadablePathEnforced(t)
	if err := os.Chmod(manifest, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(manifest, 0o644) })

	broken := notices.read(context.Background())
	if got := pluginReads.Load(); got != 3 {
		t.Fatalf("a permission-only change ran %d plugin derives, want a re-derive the cached answer cannot survive", got)
	}
	if len(broken) != 1 || broken[0].Kind != appwire.NoticeKindPluginBroken {
		t.Fatalf("read after the permission change = %+v, want the broken-plugin notice", broken)
	}
}

// Validation reads through directories: the default hooks path opens
// hooks/hooks.json, and a missing file reads as "no hooks" while a file
// the hub cannot traverse to reads as a broken plugin. An empty hooks/
// directory still enumerates without search permission — the walk sees no
// file move — so the identity must carry the directory's own stat too.
func TestHubNoticesReDeriveWhenADirectoryLosesSearchPermission(t *testing.T) {
	installDir := t.TempDir()
	hooks := filepath.Join(installDir, "hooks")
	if err := os.Mkdir(hooks, 0o755); err != nil {
		t.Fatal(err)
	}
	var pluginReads atomic.Int32
	stamp := plugins.RegistryStamp{Exists: true, ModTime: time.Unix(1, 0), Size: 10}
	notices := &hubNotices{
		plugins: func(context.Context) (appwire.PluginListResponse, error) {
			pluginReads.Add(1)
			// The fixture models the loader's distinction: opening the
			// default hooks file through a directory without search
			// permission fails, and that failure — not the file's absence —
			// is the broken-plugin answer.
			_, err := os.Open(filepath.Join(hooks, "hooks.json"))
			broken := err != nil && !os.IsNotExist(err)
			return appwire.PluginListResponse{Plugins: []appwire.PluginEntry{{
				Plugin: "code-marketplace", Marketplace: "official", Broken: broken, InstallPath: installDir,
			}}}, nil
		},
		pluginStamp: func() plugins.RegistryStamp { return stamp },
	}

	notices.read(context.Background())
	notices.read(context.Background())
	if got := pluginReads.Load(); got != 2 {
		t.Fatalf("a stable plugin world ran %d plugin derives, want the first two only", got)
	}

	// The denial injection needs a host that honors search permission.
	testperm.RequireUnreadablePathEnforced(t)
	if err := os.Chmod(hooks, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(hooks, 0o755) })

	broken := notices.read(context.Background())
	if got := pluginReads.Load(); got != 3 {
		t.Fatalf("a directory search-permission change ran %d plugin derives, want a re-derive the cached answer cannot survive", got)
	}
	if len(broken) != 1 || broken[0].Kind != appwire.NoticeKindPluginBroken {
		t.Fatalf("read after the directory permission change = %+v, want the broken-plugin notice", broken)
	}
}

// An ownership repair moves no field the identity walks by hand: chown
// changes who may read the file, which changes the broken-plugin answer,
// while leaving its mode, mtime, and size alone. The identity carries the
// inode's change time for exactly this class (the same
// apptranscript.FileChangeIdentity doc_serve and the turn cache use).
// Writing a test chown needs privileges no CI run has, and the
// privilege-free stand-ins are no-ops on the change time — chown to the
// file's own owner and a hard link both leave it still — so the test
// drives the same inode-mutation class the one way an unprivileged
// process can: touching the access time with the modification time held
// still, which moves the change time and nothing else the stamp carries.
func TestHubNoticesReDeriveWhenAFileMovesOnlyItsChangeTime(t *testing.T) {
	installDir := t.TempDir()
	skill := filepath.Join(installDir, "skill.md")
	if err := os.WriteFile(skill, []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(skill)
	if err != nil {
		t.Fatal(err)
	}
	var pluginReads atomic.Int32
	stamp := plugins.RegistryStamp{Exists: true, ModTime: time.Unix(1, 0), Size: 10}
	notices := &hubNotices{
		plugins: func(context.Context) (appwire.PluginListResponse, error) {
			pluginReads.Add(1)
			return appwire.PluginListResponse{Plugins: []appwire.PluginEntry{{
				Plugin: "code-marketplace", Marketplace: "official", InstallPath: installDir,
			}}}, nil
		},
		pluginStamp: func() plugins.RegistryStamp { return stamp },
	}

	notices.read(context.Background())
	notices.read(context.Background())
	if got := pluginReads.Load(); got != 2 {
		t.Fatalf("a stable plugin world ran %d plugin derives, want the first two only", got)
	}

	// The kernel stamps inode times from a coarse, tick-granular clock, so
	// the touch must land in a later tick than the warm reads: inside the
	// same tick, the "updated" change time would collide with the cached
	// one and the re-derive would depend on scheduler luck.
	time.Sleep(20 * time.Millisecond)
	if err := os.Chtimes(skill, info.ModTime().Add(7*time.Second), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	notices.read(context.Background())
	if got := pluginReads.Load(); got != 3 {
		t.Fatalf("an ownership-class change ran %d plugin derives, want a re-derive the cached answer cannot survive", got)
	}
}

// The seam-injected unit tests above prove the gate's rules; this one
// proves the production app turns it on. The app is built the way
// startup builds it, with a real plugin store and a real installed
// plugin, so a wiring that dropped the stamp binding — silently
// re-deriving on every pulse with every unit test green — fails here.
func TestHubNoticesProductionWiringEngagesThePluginGate(t *testing.T) {
	ctx := context.Background()
	marketplace := t.TempDir()
	if err := os.MkdirAll(filepath.Join(marketplace, ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	mj := `{"name":"acme","owner":{"name":"o"},"plugins":[{"name":"widget","source":"./plugins/widget"}]}`
	if err := os.WriteFile(filepath.Join(marketplace, ".claude-plugin", "marketplace.json"), []byte(mj), 0o644); err != nil {
		t.Fatal(err)
	}
	widget := filepath.Join(marketplace, "plugins", "widget")
	if err := os.MkdirAll(filepath.Join(widget, ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(widget, ".claude-plugin", "plugin.json"), []byte(`{"name":"widget","version":"1.0.0"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	mgr := plugins.NewManager(t.TempDir())
	if _, err := mgr.AddMarketplace(ctx, "", plugins.Source{Kind: plugins.SourceDirectory, Path: marketplace}); err != nil {
		t.Fatalf("AddMarketplace: %v", err)
	}
	if _, err := mgr.Install(ctx, "widget", "acme"); err != nil {
		t.Fatalf("Install: %v", err)
	}
	items, err := mgr.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	var installPath string
	for _, item := range items {
		if item.Plugin == "widget" {
			installPath = item.InstallPath
		}
	}
	if installPath == "" {
		t.Fatalf("List() = %+v, want the installed widget's path", items)
	}

	server, _, _, notices, _, _ := newHubAppServerWithNavigationAndTrace(
		hubcore.WebConfig{HubStateRoot: t.TempDir(), PluginManager: mgr},
		appsource.NewRegistry(), nil, nil, nil)
	t.Cleanup(func() { _ = server.Shutdown(context.Background()) })

	// Two reads over an unchanged plugin world: the first derives and
	// verifies, the second confirms the verified cache. A production
	// wiring without the stamp binding leaves the gate unengaged.
	notices.read(ctx)
	notices.read(ctx)
	if !notices.pluginGate.stable {
		t.Fatal("the production app never engaged the notices plugin gate")
	}

	// A component edit the walk sees re-derives through the real manager
	// and the broken plugin reaches the Board.
	if err := os.WriteFile(filepath.Join(installPath, ".claude-plugin", "plugin.json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	broken := notices.read(ctx)
	var found bool
	for _, notice := range broken {
		if notice.Kind == appwire.NoticeKindPluginBroken && notice.Subject == "widget" {
			found = true
		}
	}
	if !found {
		t.Fatalf("read after breaking the installed plugin = %+v, want the broken-plugin notice", broken)
	}
}

// The flight is shared, so the derive must not ride any one reader's
// cancellation: a dying request's context must not fail the answer the
// watcher's pulse joined.
func TestHubNoticesDeriveIgnoresTheLeadingReadersCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	notices := &hubNotices{
		plugins: func(ctx context.Context) (appwire.PluginListResponse, error) {
			if ctx.Err() != nil {
				return appwire.PluginListResponse{}, ctx.Err()
			}
			return appwire.PluginListResponse{Plugins: []appwire.PluginEntry{{
				Plugin: "code-marketplace", Marketplace: "official", Broken: true, InstallPath: "/tmp/nowhere",
			}}}, nil
		},
	}
	cancel()

	got := notices.read(ctx)
	if len(got) != 1 || got[0].Kind != appwire.NoticeKindPluginBroken {
		t.Fatalf("read with a cancelled context returned %+v, want the fresh derive's broken-plugin notice", got)
	}
}

// Broken comes from parsing the installed plugin's files, so a component
// file edited in place changes the answer without moving the install
// directory's own stat: the identity must walk the files, not just the
// directory.
func TestHubNoticesReDeriveWhenAPluginFileIsEditedInPlace(t *testing.T) {
	installDir := t.TempDir()
	component := filepath.Join(installDir, "skill.md")
	if err := os.WriteFile(component, []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	var pluginReads atomic.Int32
	stamp := plugins.RegistryStamp{Exists: true, ModTime: time.Unix(1, 0), Size: 10}
	notices := &hubNotices{
		plugins: func(context.Context) (appwire.PluginListResponse, error) {
			pluginReads.Add(1)
			return appwire.PluginListResponse{Plugins: []appwire.PluginEntry{{
				Plugin: "code-marketplace", Marketplace: "official", Broken: true, InstallPath: installDir,
			}}}, nil
		},
		pluginStamp: func() plugins.RegistryStamp { return stamp },
	}

	if result := notices.read(context.Background()); len(result) != 1 {
		t.Fatalf("first read = %+v, want the broken-plugin notice", result)
	}
	// An in-place rewrite moves the file's own stat and leaves the directory's
	// entry alone.
	if err := os.WriteFile(component, []byte("a much longer body of text"), 0o644); err != nil {
		t.Fatal(err)
	}

	notices.read(context.Background())
	if got := pluginReads.Load(); got != 2 {
		t.Fatalf("an in-place plugin file edit ran %d plugin derives, want a re-derive", got)
	}
}

// A daemon's refresh the issuer refused for good raises the sign-in notice
// (#2479): the refusal is noted beside the record, the evener/auth/list row
// reads it, and the notice names the instance while its access token is still
// good. A later sign-in, which saves a new record, clears it.
func TestHubNoticesNameARefusedRefresh(t *testing.T) {
	now := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
	auth := newHubAuthController(map[string]string{"OPENAI_API_KEY": ""})
	auth.stateDir = t.TempDir()
	attachTestRegistry(t, auth)
	auth.now = func() time.Time { return now }
	record := authopenai.AuthRecord{
		Version: 1, Provider: "openai", Source: authopenai.AuthSourceOAuth,
		ObtainedAt: now.Add(-time.Hour), TokenType: "Bearer", AccessToken: "stored-access-token",
		RefreshToken: "stored-refresh-token", Expiry: now.Add(time.Hour),
	}
	if err := authopenai.SaveAuth(auth.stateDir, "openai-codex", record); err != nil {
		t.Fatal(err)
	}
	notices := &hubNotices{auth: func() (appwire.AuthListResponse, error) { return auth.List(appwire.EmptyParams{}) }}
	if got, _ := notices.derive(context.Background()); len(got) != 0 {
		t.Fatalf("notices before any refusal = %+v, want none", got)
	}

	if err := authopenai.RecordRefreshRejection(auth.stateDir, "openai-codex", record, now); err != nil {
		t.Fatal(err)
	}
	want := []appwire.HubNotice{{ID: "signInRequired:openai-codex", Kind: appwire.NoticeKindSignInRequired, Subject: "openai-codex"}}
	if got, _ := notices.derive(context.Background()); !reflect.DeepEqual(got, want) {
		t.Fatalf("notices after a refusal = %+v, want %+v", got, want)
	}

	record.RefreshToken = "fresh-refresh-token"
	if err := authopenai.SaveAuth(auth.stateDir, "openai-codex", record); err != nil {
		t.Fatal(err)
	}
	if got, _ := notices.derive(context.Background()); len(got) != 0 {
		t.Fatalf("notices after signing in again = %+v, want none", got)
	}
}
