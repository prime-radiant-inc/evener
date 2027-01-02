package hub

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubedge"
	"primeradiant.com/evener/cmd/evener-hub/internal/sshconn"
	"primeradiant.com/evener/internal/credentials"
	"primeradiant.com/evener/internal/hubendpoint"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/rendezvous"
)

const hubSocketTestToken = "hub-socket-test-token"

// countingListener counts the connections its listener admits.
type countingListener struct {
	net.Listener
	accepted *atomic.Int32
}

func (l countingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err == nil {
		l.accepted.Add(1)
	}
	return conn, err
}

func hubSocketTestDeps(ctx context.Context) mainDeps {
	deps := defaultMainDeps()
	deps.ensureDirs = func() error { return nil }
	deps.loadRegistry = hermeticRegistryLoader
	deps.loadCredentials = func(string) (*credentials.Store, error) { return &credentials.Store{}, nil }
	deps.startLivePrefetch = func(context.Context, *hubcore.ProviderRegistry, *hubAuthController, func(func()), func()) {}
	deps.startLaunchPrefetch = func(context.Context, *WebServer, func(func())) {}
	deps.notifyContext = func(context.Context, ...os.Signal) (context.Context, context.CancelFunc) { return ctx, func() {} }
	return deps
}

// runSocketTestHub runs the real hub on the config at path until the returned
// stop, and counts the connections its TCP listener admits.
func runSocketTestHub(t *testing.T, path, state string) (tcp *atomic.Int32, stop func()) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(state, hubedge.TokenFileName), []byte(hubSocketTestToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	tcp = &atomic.Int32{}
	served := make(chan struct{})
	deps := hubSocketTestDeps(ctx)
	listen := deps.listen
	deps.listen = func(ctx context.Context, network, addr string) (net.Listener, error) {
		listener, err := listen(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return countingListener{Listener: listener, accepted: tcp}, nil
	}
	deps.serve = func(ctx context.Context, srv hubHTTPServer) error { close(served); return serveHub(ctx, srv) }
	done := make(chan error, 1)
	go func() { done <- runMain([]string{"--config", path}, io.Discard, deps) }()
	stopped := false
	stop = func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		if err := <-done; err != nil {
			t.Errorf("runMain: %v", err)
		}
	}
	t.Cleanup(stop)
	select {
	case <-served:
	case <-time.After(testwait.Budget(t)):
		t.Fatal("hub did not reach serving")
	}
	return tcp, stop
}

// useHubLocally runs the endpoint, login-url and attach commands against the
// hub selected by the config at path and requires each to reach it.
func useHubLocally(t *testing.T, path string) {
	t.Helper()
	if report := endpointCommand(t, path); report.State != "running" || report.Running == nil || report.Running.BootID != hubBootID {
		t.Fatalf("endpoint report: %+v", report)
	}
	var link, stderr bytes.Buffer
	if err := runLoginURL([]string{"--config", path}, &link, &stderr, defaultMainDeps()); err != nil {
		t.Fatalf("login-url: %v", err)
	}
	if !strings.Contains(link.String(), hubedge.SignInCodePath) {
		t.Fatal("login-url printed no sign-in link")
	}
	attachToHubLocally(t, path, defaultMainDeps())
}

func attachToHubLocally(t *testing.T, path string, deps mainDeps) {
	t.Helper()
	bridge, controller := net.Pipe()
	defer bridge.Close()
	defer controller.Close()
	ctx, cancel := context.WithTimeout(t.Context(), testwait.Budget(t))
	defer cancel()
	deps.stdin, deps.stdout = bridge, bridge
	deps.notifyContext = func(context.Context, ...os.Signal) (context.Context, context.CancelFunc) {
		return context.WithCancel(ctx)
	}
	done := make(chan error, 1)
	go func() {
		err := runAttach([]string{"--stdio", "--config", path}, io.Discard, deps)
		_ = bridge.Close()
		done <- err
	}()
	client := appwire.NewClient(appwire.NewStreamTransport(controller))
	client.Start(ctx)
	defer client.Close()
	if _, err := client.Initialize(ctx, appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}); err != nil {
		t.Fatalf("initialize through attach: %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("attach: %v", err)
	}
}

func TestLocalCommandsReachTheHubOverItsSocket(t *testing.T) {
	for name, stateRoot := range map[string]func(t *testing.T, root string) string{
		"short state root": func(t *testing.T, _ string) string {
			dir, err := os.MkdirTemp("/tmp", "evr-test-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			return dir
		},
		"state root too deep for a socket address": func(_ *testing.T, root string) string {
			return filepath.Join(root, strings.Repeat("s", 120))
		},
	} {
		t.Run(name, func(t *testing.T) {
			root, _ := endpointTestRoot(t)
			state := stateRoot(t, root)
			if err := os.MkdirAll(state, 0o700); err != nil {
				t.Fatal(err)
			}
			path := endpointTestConfig(t, root, state, "127.0.0.1:0")
			tcp, stop := runSocketTestHub(t, path, state)
			useHubLocally(t, path)
			if got := tcp.Load(); got != 0 {
				t.Fatalf("local commands opened %d TCP connections, want none", got)
			}
			socket := filepath.Join(state, "hub.sock")
			target, err := filepath.EvalSymlinks(socket)
			if err != nil {
				t.Fatal(err)
			}
			stop()
			for _, p := range []string{socket, target} {
				if _, err := os.Lstat(p); !os.IsNotExist(err) {
					t.Fatalf("%s survived the hub: %v", p, err)
				}
			}
		})
	}
}

// A hub that cannot place its socket, or whose socket this process cannot
// reach, is still reached at its TCP listener.
func TestLocalCommandsReachAHubWithoutASocketOverTCP(t *testing.T) {
	t.Run("nothing can be created at the socket path", func(t *testing.T) {
		root, state := endpointTestRoot(t)
		if err := os.MkdirAll(filepath.Join(state, "hub.sock", "occupied"), 0o700); err != nil {
			t.Fatal(err)
		}
		path := endpointTestConfig(t, root, state, "127.0.0.1:0")
		tcp, _ := runSocketTestHub(t, path, state)
		useHubLocally(t, path)
		if tcp.Load() == 0 {
			t.Fatal("local commands opened no TCP connection to a hub without a socket")
		}
	})
	t.Run("the socket answers nobody", func(t *testing.T) {
		root, state := endpointTestRoot(t)
		path := endpointTestConfig(t, root, state, "127.0.0.1:0")
		tcp, _ := runSocketTestHub(t, path, state)
		socket := filepath.Join(state, "hub.sock")
		if err := os.Remove(socket); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(root, "gone.sock"), socket); err != nil {
			t.Fatal(err)
		}
		useHubLocally(t, path)
		if tcp.Load() == 0 {
			t.Fatal("local commands opened no TCP connection past an unreachable socket")
		}
	})
}

// A command that found the hub on its socket sends its credential nowhere else,
// even when another process answers health identically on the hub's old port.
func TestCredentialStaysOnTheSocketDiscoveryUsed(t *testing.T) {
	root, state := endpointTestRoot(t)
	path := endpointTestConfig(t, root, state, "127.0.0.1:0")
	_, stop := runSocketTestHub(t, path, state)
	discovered, err := resolveHubEndpoint(t.Context(), endpointOptions{configPath: path, configExplicit: true}, defaultMainDeps())
	if err != nil || discovered.Running == nil {
		t.Fatalf("discovery: %+v, %v", discovered, err)
	}
	record := *discovered.Running
	stop()

	listener, err := net.Listen("tcp", record.BoundAddr)
	if err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_ = json.NewEncoder(w).Encode(hubendpoint.VerifiedHealth{BootID: record.BootID, HubAddr: record.BoundAddr, StartedAt: record.StartedAt})
	})}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	defer func() { _ = server.Close(); <-done }()

	if _, err := createSignInLink(t.Context(), record, hubSocketTestToken); err == nil {
		t.Error("a hub that is gone made a sign-in link")
	}
	if got := requests.Load(); got != 0 {
		t.Errorf("the old port received %d requests, want none", got)
	}
}

// A crashed hub leaves its record and its socket behind. The next hub to take
// the lock withdraws the record before the rest of startup, so a reader sees a
// hub that is starting; a command that needs the hub waits for it.
func TestHubWithdrawsAStaleEndpointAsSoonAsItOwnsTheLock(t *testing.T) {
	for name, useHub := range map[string]func(t *testing.T, path string, deps mainDeps){
		"attach": attachToHubLocally,
		"login-url": func(t *testing.T, path string, deps mainDeps) {
			if err := runLoginURL([]string{"--config", path}, io.Discard, io.Discard, deps); err != nil {
				t.Fatalf("login-url: %v", err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			root, state := endpointTestRoot(t)
			path := endpointTestConfig(t, root, state, "127.0.0.1:0")
			_, stop := runSocketTestHub(t, path, state)
			record := filepath.Join(state, "hub-endpoint.json")
			stale, err := os.ReadFile(record)
			if err != nil {
				t.Fatal(err)
			}
			stop()
			if err := os.WriteFile(record, stale, 0o600); err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithCancel(context.Background())
			deps := hubSocketTestDeps(ctx)
			starting, proceed := make(chan struct{}), make(chan struct{})
			finishStarting := sync.OnceFunc(func() { close(proceed) })
			loadToken := deps.loadAuthToken
			deps.loadAuthToken = func(stateRoot string) (string, error) {
				close(starting)
				<-proceed
				return loadToken(stateRoot)
			}
			done := make(chan error, 1)
			go func() { done <- runMain([]string{"--config", path}, io.Discard, deps) }()
			t.Cleanup(func() {
				cancel()
				finishStarting()
				if err := <-done; err != nil {
					t.Errorf("runMain: %v", err)
				}
			})
			select {
			case <-starting:
			case <-time.After(testwait.Budget(t)):
				t.Fatal("hub did not start")
			}
			if report := endpointCommand(t, path); report.State != "starting" {
				t.Fatalf("endpoint while the next hub starts: %+v", report)
			}

			// Every endpoint read loads the config, so a second load means the
			// command saw the starting hub and is waiting for it.
			reader := defaultMainDeps()
			loadConfig := reader.loadConfig
			var reads atomic.Int32
			reader.loadConfig = func(path string, explicit bool) (Config, error) {
				if reads.Add(1) == 2 {
					finishStarting()
				}
				return loadConfig(path, explicit)
			}
			useHub(t, path, reader)
		})
	}
}

func TestHubDisplayName(t *testing.T) {
	long := strings.Repeat("é", 200)
	for _, tc := range []struct {
		name, setting, hostname, want string
	}{
		{"the setting beats the hostname", "Attic", "studio.local", "Attic"},
		{"a blank setting falls back to the hostname", " \t ", "studio.local", "studio"},
		{"only a trailing .local is dropped", "", "studio.local.lan", "studio.local.lan"},
		{"control characters are dropped from the setting", " At\x1b\ntic\x00 ", "studio", "Attic"},
		{"control characters are dropped from the hostname", "", "stu\x07dio.local\n", "studio"},
		{"a setting of only control characters falls back", "\x01\x02", "studio", "studio"},
		{"neither gives a name", "", "", ""},
	} {
		if got := hubDisplayName(tc.setting, tc.hostname); got != tc.want {
			t.Errorf("%s: hubDisplayName(%q, %q) = %q, want %q", tc.name, tc.setting, tc.hostname, got, tc.want)
		}
	}
	got := hubDisplayName(long, "studio")
	if utf8.RuneCountInString(got) != appwire.HubNameRunes || !strings.HasPrefix(long, got) {
		t.Errorf("a long name was not cut to %d runes: %d", appwire.HubNameRunes, utf8.RuneCountInString(got))
	}
}

// TestHubInitializeSendsTheNameInHubToml pins the path from the config key to
// the handshake of the web server the hub starts.
func TestHubInitializeSendsTheNameInHubToml(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "hub.toml")
	if err := os.WriteFile(path, []byte("hub_name = \"Attic\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	r := newStoreRuntime(filepath.Join(root, "index.db"))
	r.cfg.HubName = cfg.HubName
	closeStores, err := r.openStores()
	if err != nil {
		t.Fatalf("openStores: %v", err)
	}
	t.Cleanup(closeStores)
	web, closeWeb := r.buildWeb(nil, "test-host")
	t.Cleanup(closeWeb)

	message := web.appRPC.NewConnection("test").HandleMessage(context.Background(), appwire.RequestMessage(appwire.NewIntID(1), appwire.MethodInitialize, appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}))
	if message.Response == nil {
		t.Fatalf("initialize response = %#v, want success", message)
	}
	response, ok := message.Response.Result.(appwire.InitializeResponse)
	if !ok {
		t.Fatalf("initialize result = %T, want appwire.InitializeResponse", message.Response.Result)
	}
	if got := response.ServerInfo.HubName; got != "Attic" {
		t.Errorf("ServerInfo.HubName = %q, want the hub.toml hub_name", got)
	}
}

// The name the hub identifies with on its hosts' bridges is the name it
// reports to clients in initialize: hub.toml's hub_name, else the machine's
// hostname, resolved once for both.
func TestRunMainNamesTheHubAlikeToHostsAndClients(t *testing.T) {
	prior := hubHostname
	hubHostname = func() (string, error) { return "studio.local", nil }
	defer func() { hubHostname = prior }()
	for _, tc := range []struct {
		name, setting, want string
	}{
		{"the setting names the hub", "Attic", "Attic"},
		{"the hostname names the hub", "", "studio"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, cfg, deps := newTraceMainTestDeps(t)
			loadConfig := deps.loadConfig
			deps.loadConfig = func(path string, create bool) (Config, error) {
				loaded, err := loadConfig(path, create)
				loaded.HubName = tc.setting
				return loaded, err
			}
			var got sshconn.Options
			deps.newSSHManager = func(reg *hostreg.Registry, opts sshconn.Options) *sshconn.Manager {
				got = opts
				return sshconn.New(reg, opts)
			}
			var reported string
			deps.afterWeb = func(web *WebServer) {
				message := web.appRPC.NewConnection("test").HandleMessage(context.Background(), appwire.RequestMessage(appwire.NewIntID(1), appwire.MethodInitialize, appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}))
				response, ok := message.Response.Result.(appwire.InitializeResponse)
				if !ok {
					t.Fatalf("initialize result = %#v, want appwire.InitializeResponse", message.Response)
				}
				reported = response.ServerInfo.HubName
			}
			var stderr bytes.Buffer
			if err := runMain([]string{"-addr", cfg.Addr, "-evener", "/bin/evener"}, &stderr, deps); err != nil {
				t.Fatalf("runMain: %v, stderr=%s", err, stderr.String())
			}
			if got.SessionToolsHubName != tc.want || reported != tc.want {
				t.Fatalf("the hosts' bridges identify as %q and initialize reports %q, want %q for both", got.SessionToolsHubName, reported, tc.want)
			}
		})
	}
}

// newAttentionPokeFixture builds the runtime's production navigation
// invalidation wiring for the poke tests. The attention watcher only recomputes
// on its own five-second tick unless something pokes it, so each store's change
// must reach the poke channel; the remote refresher has its own channel that a
// cache change must not feed.
func newAttentionPokeFixture(t *testing.T) (*hubRuntime, string) {
	t.Helper()
	root := t.TempDir()
	runDir := filepath.Join(root, "run")
	roster := hubcore.NewRoster(runDir, fakeProber{sessionID: "sess-poke-1", status: "idle"})
	r := &hubRuntime{
		hubStateRoot:  root,
		stderr:        io.Discard,
		roster:        roster,
		past:          closeOnCleanup(t, hubcore.NewPastIndex(filepath.Join(root, "past"))),
		archive:       closeOnCleanup(t, hubcore.NewArchiveStore(filepath.Join(root, "archive.db"))),
		favorite:      closeOnCleanup(t, hubcore.NewFavoriteStore(filepath.Join(root, "favorite.db"))),
		remoteCache:   &hubcore.RemoteThreadCache{},
		pinSections:   closeOnCleanup(t, hubcore.NewPinSectionStore(filepath.Join(root, "pins.db"))),
		sessionSeen:   closeOnCleanup(t, hubcore.NewSessionSeenStore(filepath.Join(root, "seen.db"))),
		inputs:        &hubcore.InputsVersion{},
		attentionPoke: make(chan struct{}, 1),
		remotePoke:    make(chan struct{}, 1),
	}
	r.wireNavigationInvalidation(newTestWebServer(t))
	return r, runDir
}

// TestRosterChangePokesTheAttentionWatcher pins the production wiring behind
// attention freshness for local changes: a roster change must poke the
// attention watcher. Without the poke this test blocks until its bound because
// nothing else in the fixture can deliver a poke.
func TestRosterChangePokesTheAttentionWatcher(t *testing.T) {
	t.Parallel()
	r, runDir := newAttentionPokeFixture(t)

	writeRendezvous(t, runDir, rendezvous.Entry{
		Protocol:   appwire.ProtocolVersion,
		PID:        os.Getpid(),
		Endpoint:   "ws://127.0.0.1:1",
		SessionID:  "sess-poke-1",
		ThreadID:   "sess-poke-1",
		InstanceID: "sess-poke-1",
	})
	r.roster.Refresh()

	waitNavigationSignal(t, r.attentionPoke, "a roster change to poke the attention watcher")
	requireNoRemotePoke(t, r.remotePoke, "a local roster change")
}

// TestRemoteCacheChangePokesTheAttentionWatcher pins the same freshness for
// remote changes: sessions on another host reach the hub only through the
// remote-thread cache, so a cache change must poke the attention watcher too.
// The refresher published, or a host removal pruned, that change, so it must
// not be poked back to re-walk every attached host for nothing.
func TestRemoteCacheChangePokesTheAttentionWatcher(t *testing.T) {
	t.Parallel()
	r, _ := newAttentionPokeFixture(t)

	r.remoteCache.Store(remoteThreadSnapshotForTest([]appwire.Thread{{ID: "remote-thread", Source: "remote-host"}}, true), nil)

	waitNavigationSignal(t, r.attentionPoke, "a remote-cache change to poke the attention watcher")
	requireNoRemotePoke(t, r.remotePoke, "a remote-cache change")

	// RemoveSource has its own onChange call site, so a host removal must poke
	// the watcher too.
	r.remoteCache.RemoveSource("remote-host")
	waitNavigationSignal(t, r.attentionPoke, "a remote-cache removal to poke the attention watcher")
	requireNoRemotePoke(t, r.remotePoke, "a remote-cache removal")
}

// requireNoRemotePoke fails when a change wakes the remote-thread refresher.
func requireNoRemotePoke(t *testing.T, signal <-chan struct{}, change string) {
	t.Helper()
	select {
	case <-signal:
		t.Fatalf("%s must not wake the remote-thread refresher", change)
	default:
	}
}

func newStoreRuntime(durable string) *hubRuntime {
	root := filepath.Dir(durable)
	r := &hubRuntime{
		cfg: Config{
			RunDir:      filepath.Join(root, "run"),
			StateGlob:   filepath.Join(root, "states", "*"),
			PastIndexDB: durable,
		},
		hubStateRoot: filepath.Join(root, "hub"),
		stderr:       io.Discard,
		deps: mainDeps{
			loadAuthToken: func(string) (string, error) { return "auth-token", nil },
		},
	}
	r.cfg.HubStateRoot = r.hubStateRoot
	return r
}

// The session-search writer must not share a database with the archive store:
// a full FTS rebuild holds an immediate write transaction for longer than the
// archive's busy timeout.
func TestOpenStoresIsolatesSessionSearchMirror(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	// The durable file sits at the name a path-derived directory would reserve.
	durable := filepath.Join(root, "session-search")
	if err := os.WriteFile(durable, nil, 0o600); err != nil {
		t.Fatalf("create durable index: %v", err)
	}
	if err := os.Chmod(durable, 0o644); err != nil {
		t.Fatal(err)
	}
	mirror := durable + ".session-search.db"
	r := newStoreRuntime(durable)
	closeStores, err := r.openStores()
	if err != nil {
		t.Fatalf("openStores: %v", err)
	}
	t.Cleanup(closeStores)

	info, err := os.Stat(durable)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Errorf("existing durable index mode = %#o, want 0600", mode)
	}
	if sqliteHasTable(t, durable, "past_sessions_fts") {
		t.Fatalf("durable index %q contains a session-search FTS table", durable)
	}
	searchDB := sessionSearchDBPath(r.pastIndexDB)
	if searchDB != mirror {
		t.Fatalf("resolved session-search path = %q, want %q", searchDB, mirror)
	}
	if sqliteHasTable(t, searchDB, "past_sessions_fts") {
		t.Fatalf("session-search mirror %q was written before the startup publish", searchDB)
	}
	if _, err := r.past.RebuildContext(context.Background()); err != nil {
		t.Fatalf("publish session-search mirror: %v", err)
	}
	if !sqliteHasTable(t, searchDB, "past_sessions_fts") {
		t.Fatalf("session-search mirror %q has no FTS table after publish", searchDB)
	}

	holder, err := sql.Open("sqlite", "file:"+searchDB+"?_pragma=busy_timeout(0)&_txlock=immediate")
	if err != nil {
		t.Fatalf("open session-search lock holder: %v", err)
	}
	t.Cleanup(func() { _ = holder.Close() })
	tx, err := holder.Begin()
	if err != nil {
		t.Fatalf("begin session-search writer transaction: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	if _, err := tx.Exec(`UPDATE past_sessions_fts_state SET seq = seq + 1`); err != nil {
		t.Fatalf("hold session-search write lock: %v", err)
	}

	key := hubcore.ArchiveKey{Kind: "session", ID: "during-rebuild"}
	if err := r.archive.Set("", key.Kind, key.ID, true, time.Unix(1, 0)); err != nil {
		t.Fatalf("archive Set while session search held %q: %v", searchDB, err)
	}
	web, closeWeb := r.buildWeb(nil, "test-host")
	t.Cleanup(closeWeb)
	overview := settingsHubOverview(web.cfg)
	if overview == nil || overview.PastIndex == nil ||
		overview.PastIndex.Path != tildeHome(mirror) || overview.PastIndex.Size == "" {
		t.Fatalf("settings past index = %+v, want path %q with a size", overview, tildeHome(mirror))
	}
	decisions, err := r.archive.Decisions()
	if err != nil {
		t.Fatalf("archive Decisions while session search held %q: %v", searchDB, err)
	}
	if !decisions[key] {
		t.Fatalf("archive decision %+v = false, want true", key)
	}
}

// Pad an unindexed field so the fixture occupies many pages without spending
// time tokenizing a huge prompt.
const legacySessionSearchFixture = `
CREATE VIRTUAL TABLE IF NOT EXISTS past_sessions_fts USING fts5(
id,
name,
original_prompt,
working_dir,
state_dir UNINDEXED,
sort_rank UNINDEXED,
tokenize='trigram remove_diacritics 1'
);
INSERT INTO past_sessions_fts(original_prompt, state_dir) VALUES ('obsolete', zeroblob(524288));
CREATE TABLE IF NOT EXISTS past_sessions_fts_state(
owner INTEGER NOT NULL,
seq INTEGER NOT NULL
);
INSERT INTO past_sessions_fts_state VALUES (7, 1);`

func TestOpenStoresReclaimsLegacySessionSearch(t *testing.T) {
	t.Parallel()
	durable := filepath.Join(t.TempDir(), "index.db")
	db, err := sql.Open("sqlite", durable)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), legacySessionSearchFixture); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(durable)
	if err != nil {
		t.Fatal(err)
	}
	r := newStoreRuntime(durable)
	closeStores, err := r.openStores()
	if err != nil {
		t.Fatal(err)
	}
	// Reclamation drops the legacy tables from the durable index; the sibling
	// mirror's tables exist once the deferred publish writes them.
	if _, err := r.past.RebuildContext(context.Background()); err != nil {
		t.Fatalf("publish session-search mirror: %v", err)
	}
	closeStores()
	after, err := os.Stat(durable)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("durable index: %d -> %d bytes", before.Size(), after.Size())
	if after.Size() >= before.Size()/2 {
		t.Error("legacy pages not reclaimed")
	}
	for _, table := range []string{"past_sessions_fts", "past_sessions_fts_state"} {
		if sqliteHasTable(t, durable, table) {
			t.Errorf("durable index still contains %s", table)
		}
		if !sqliteHasTable(t, sessionSearchDBPath(durable), table) {
			t.Errorf("sibling mirror missing %s", table)
		}
	}
}

func TestOpenStoresResumesLegacySessionSearchCleanup(t *testing.T) {
	t.Parallel()
	durable := filepath.Join(t.TempDir(), "index.db")
	id, err := hubcore.NewHubIdentityStore(durable).HubID()
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", durable)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	// A previous process exited between the committed DROP and VACUUM.
	if _, err := db.ExecContext(t.Context(), legacySessionSearchFixture+`DROP TABLE past_sessions_fts`); err != nil {
		t.Fatal(err)
	}
	start := func(wantWarning bool) {
		t.Helper()
		r := newStoreRuntime(durable)
		var logs bytes.Buffer
		r.stderr = &logs
		closeStores, err := r.openStores()
		if err != nil {
			t.Fatal(err)
		}
		closeStores()
		if r.sessionToolsHubID != id || (logs.Len() > 0) != wantWarning {
			t.Fatalf("hub ID = %q, want %q; want warning = %t, logs = %q", r.sessionToolsHubID, id, wantWarning, logs.String())
		}
	}
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(t.Context(), `UPDATE past_sessions_fts_state SET seq = 2`); err != nil {
		t.Fatal(err)
	}
	start(true)
	if !sqliteHasTable(t, durable, "past_sessions_fts_state") {
		t.Fatal("busy cleanup lost its retry signal")
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	start(false)
	if sqliteHasTable(t, durable, "past_sessions_fts_state") {
		t.Fatal("cleanup did not finish after the writer released the index")
	}
	var free, version, next int
	if err := db.QueryRowContext(t.Context(), `SELECT freelist_count, data_version FROM pragma_freelist_count, pragma_data_version`).Scan(&free, &version); err != nil {
		t.Fatal(err)
	}
	if free > 1 { // the final DROP may free the marker's own page
		t.Fatalf("retry left %d free pages", free)
	}
	start(false)
	if err := db.QueryRowContext(t.Context(), `PRAGMA data_version`).Scan(&next); err != nil || next != version {
		t.Fatalf("clean restart wrote the durable index: data_version %d -> %d, err = %v", version, next, err)
	}
}

func sqliteHasTable(t *testing.T, dbPath, table string) bool {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open %s: %v", dbPath, err)
	}
	defer func() { _ = db.Close() }()
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&count); err != nil {
		t.Fatalf("read tables from %s: %v", dbPath, err)
	}
	return count > 0
}

// unbuiltDist is the embed a plain `go build` produces: only PLACEHOLDER, so
// no page route can serve the app shell.
func unbuiltDist() fs.FS {
	return fstest.MapFS{"PLACEHOLDER": &fstest.MapFile{Data: []byte("run make build-web")}}
}

func TestAnnounceHubWarnsWhenWebAppUnbuilt(t *testing.T) {
	record := hubendpoint.Record{
		BoundAddr:           "127.0.0.1:9180",
		RequestedListenAddr: "127.0.0.1:9180",
		ListenSource:        "config",
	}
	hostname := func() (string, error) { return "hub.example", nil }
	announce := func(dist fs.FS) string {
		var buf bytes.Buffer
		announceHub(t.Context(), &buf, record, "/run/dir", "/state/root", hubedge.LoadBrowserSessions("", "auth-token", slog.New(slog.DiscardHandler)).CreateSignInCode, hostname, dist)
		return buf.String()
	}

	built := announce(spaDist())
	unbuilt := announce(unbuiltDist())
	var warning bytes.Buffer
	warnUnbuiltWebApp(&warning, unbuiltDist())
	if warning.Len() == 0 {
		t.Fatal("unbuilt dist wrote no warning")
	}
	if strings.HasSuffix(built, warning.String()) {
		t.Fatal("built announcement emitted the unbuilt warning")
	}
	if extra := strings.TrimPrefix(unbuilt, built); extra != warning.String() {
		t.Fatalf("unbuilt announcement trailing output = %q, want exactly the helper's warning %q", extra, warning.String())
	}
}

func TestWarnUnbuiltWebApp(t *testing.T) {
	var buf bytes.Buffer
	warnUnbuiltWebApp(&buf, unbuiltDist())
	if strings.TrimSpace(buf.String()) == "" {
		t.Fatal("unbuilt dist wrote no warning")
	}

	buf.Reset()
	warnUnbuiltWebApp(&buf, spaDist())
	if buf.Len() != 0 {
		t.Fatalf("built dist wrote a warning: %q", buf.String())
	}
}

// stateWatchingSource is a scripted host that reports every Online() read, so a test
// can wait for a notices derive to have happened instead of sleeping. A notices
// derive asks each registered source for this once (hostNotices).
type stateWatchingSource struct {
	*offlineStubSource

	mu     sync.Mutex
	online bool
	reads  chan struct{}
}

func (s *stateWatchingSource) Online() bool {
	s.mu.Lock()
	online := s.online
	s.mu.Unlock()
	select {
	case s.reads <- struct{}{}:
	default:
	}
	return online
}

func (s *stateWatchingSource) setOnline(online bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.online = online
}

// waitRead blocks until a notices derive has read this source's online state.
func (s *stateWatchingSource) waitRead(t *testing.T, when string) {
	t.Helper()
	testwait.Receive(t, "the notices derive ("+when+")", s.reads)
}

func newStateWatchingSource(id string, online bool) *stateWatchingSource {
	return &stateWatchingSource{
		offlineStubSource: &offlineStubSource{scriptedAppSource: &scriptedAppSource{id: id}},
		online:            online,
		reads:             make(chan struct{}, 64),
	}
}

// remoteWakeThread is a session on another host with a pending approval. The
// roster alone cannot carry it (#2529), so its row in the Manager roster and
// its needs_you attention event are both proof that the wake derived from the
// remote-inclusive snapshot.
func remoteWakeThread() appwire.Thread {
	return appwire.Thread{
		ID:        "wake-remote",
		SessionID: "wake-remote",
		Source:    "wake-live-host",
		Name:      "Remote wake session",
		Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
		Evener: appwire.EvenerThread{
			Ref:                "wake-live-host:wake-remote",
			PendingEscalations: []appwire.SandboxEscalationRequested{{}},
		},
	}
}

// TestHubSnapshotWakePublishesAllThreeSnapshots pins #6422's contract: the
// hub's three periodic snapshots — the Manager roster, the attention event, and
// the notices list — all move on ONE production wake.
//
// The watchers start through startHubSnapshotWatchers, their production entry
// point, with hubTicker replaced so the ticker's channel is this test's. One
// send on that channel is one production tick. Against the pre-#6422 wiring —
// attention and notices each starting a watcher of their own, each taking its
// own ticker over the same replaced channel — a single send is received by
// exactly one of the two, so at least one snapshot always stays where it was
// and this test fails. Which assertion fires varies; that it fails does not.
//
// Every wait is on a channel the code under test writes. The fixed timeouts
// only bound a failure.
func TestHubSnapshotWakePublishesAllThreeSnapshots(t *testing.T) {
	root := t.TempDir()
	// One host stays online and owns the remote session whose approval the
	// attention half must see; it is the host whose derive this test waits on.
	liveHost := newStateWatchingSource("wake-live-host", true)
	// Another host is up at the baseline and goes offline below: a host that
	// started offline would already be in the announced notices, so its notice
	// could not prove the tick re-derived anything.
	offlineHost := newStateWatchingSource("wake-offline-host", true)

	cache := &hubcore.RemoteThreadCache{}
	archive := closeOnCleanup(t, hubcore.NewArchiveStore(filepath.Join(root, "archive.db")))
	hub, web := newHubRPCTestServerWithWeb(t, hubcore.WebConfig{
		Past:              closeOnCleanup(t, hubcore.NewPastIndex(filepath.Join(root, "projects", "*"))),
		Roster:            hubcore.NewRosterWithEntries(),
		Archive:           archive,
		RemoteThreadCache: cache,
	})
	defer hub.Close()
	// Both hosts are registered on the one source registry the notices and the
	// navigation tree read, the way newHubSourceRegistry wires production hosts.
	web.sources.Add(liveHost)
	web.sources.Add(offlineHost)
	client := dialHubRPCInitialized(t, hub)

	sub, err := web.navigation.roster.Subscribe(appwire.ManagerView{Ref: "local:manager", Manager: true})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Cancel()

	ticks := make(chan time.Time)
	oldTicker := hubTicker
	hubTicker = func(time.Duration) (<-chan time.Time, func()) { return ticks, func() {} }
	ctx, cancel := context.WithCancel(context.Background())
	// Unbuffered: a send is accepted only by a watcher already selecting, so a
	// returning send proves the attention watcher's initial seed run has
	// finished. The seed is silent by design (#spec v5), and the changes below
	// must land after it or the tick would find nothing to announce.
	poke := make(chan struct{})
	stopped := make(chan struct{})
	// A synchronous starter: the wake loop runs on this goroutine, so
	// close(stopped) means every watcher it owns has returned — including the
	// notices watcher, which the wake waits for. Nothing is still reading the
	// archive store or broadcasting through the server when the test's cleanups
	// close them.
	go func() {
		defer close(stopped)
		startHubSnapshotWatchers(ctx, func(fn func()) { fn() }, poke, archive, web)
	}()
	t.Cleanup(func() {
		hubTicker = oldTicker
		cancel()
		<-stopped
	})

	// Prove the starter blocks rather than spawning and returning: an async
	// starter (func(fn func()) { go fn() }) closes stopped immediately, and then
	// the cleanup's <-stopped above would wait for nothing while watchers kept
	// using the archive store and server the cleanups close.
	select {
	case <-stopped:
		t.Fatal("startHubSnapshotWatchers returned while the wake loop was running: the starter must run the wake inline")
	default:
	}

	// Both baselines, waited on rather than slept on:
	// the notices watcher reads its announced set when it starts, and
	// hostNotices walks the sources in sorted ID order, so "wake-offline-host"
	// is the last one any derive reads. Waiting on it means the whole baseline
	// derive finished, including the state this test's assertion depends on.
	offlineHost.waitRead(t, "baseline")
	// and the attention watcher seeds before it selects; the poke that returns
	// proves it has.
	select {
	case poke <- struct{}{}:
	case <-time.After(10 * time.Second):
		t.Fatal("the attention watcher never reached its loop")
	}

	// Three changes, none of them a write through this hub:
	// a remote session with a pending approval appears,
	cache.Store(remoteThreadSnapshotForTest([]appwire.Thread{remoteWakeThread()}, true), nil)
	// and the other host is reported offline.
	offlineHost.setOnline(false)

	// One wake.
	select {
	case ticks <- time.Time{}:
	case <-time.After(10 * time.Second):
		t.Fatal("no watcher accepted a tick")
	}

	// One loop reads both streams, so a broadcast that arrives first cannot be
	// consumed by the assertion that is not looking for it.
	var rosterMoved, attentionMoved, noticesMoved bool
	deadline := time.After(10 * time.Second)
	for !rosterMoved || !attentionMoved || !noticesMoved {
		select {
		case update := <-sub.Updates:
			for _, event := range update.Events {
				if event.Ref == "wake-live-host:wake-remote" {
					rosterMoved = true
				}
			}
		case notif := <-client.Notifications():
			switch notif.Method {
			case appwire.NotifyEvenerAttentionChanged:
				var payload appwire.AttentionChangedPayload
				if err := json.Unmarshal(notif.Params, &payload); err != nil {
					t.Fatalf("decode %s: %v", notif.Method, err)
				}
				for _, changed := range payload.Changed {
					// A remote row's session ID is its ref text (source:thread),
					// which is what the derivation keys the entry by.
					if changed.ID == "wake-live-host:wake-remote" && changed.Level == "needs_you" && changed.ApprovalPending {
						attentionMoved = true
					}
				}
			case appwire.NotifyEvenerNoticesChanged:
				var payload appwire.NoticesListResponse
				if err := json.Unmarshal(notif.Params, &payload); err != nil {
					t.Fatalf("decode %s: %v", notif.Method, err)
				}
				for _, notice := range payload.Notices {
					if notice.Kind == appwire.NoticeKindHostOffline && notice.Subject == "wake-offline-host" {
						noticesMoved = true
					}
				}
			}
		case <-deadline:
			t.Fatalf("one wake published roster=%t attention=%t notices=%t, want all three", rosterMoved, attentionMoved, noticesMoved)
		}
	}
}
