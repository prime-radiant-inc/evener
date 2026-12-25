package hub

import (
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/httpsec"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubedge"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/plugins"
)

// WebServer wires routes and middleware.
type WebServer struct {
	pairings   *devicePairings
	voice      *voiceService
	cfg        hubcore.WebConfig
	appRPC     *appserver.Server
	navigation *NavigationService
	sources    *appsource.Registry
	startedAt  time.Time
	// hostAdmin is the remote-admin proxy controller owning the per-host
	// config-notification fan-outs. main.go binds its hostAttached wakeup to
	// the sshconn attach-event path so an EventAttached rebinds a
	// backoff-sleeping fan-out immediately.
	hostAdmin *hubHostAdminController
	// hostManage is the host-management controller (add/list/status/remove/
	// update). main.go binds its event recorder to the same sshconn lifecycle
	// path, so host rows retain attach state from the manager's events.
	hostManage *hubHostManager
	// notices derives the Board's notices (S11); main.go runs its watcher.
	notices *hubNotices
	// auth is the hub's credential controller, for the live listings this
	// server runs outside an RPC (the picker's, the background prefetch):
	// they record what a provider said about a credential (#3539).
	auth *hubAuthController
	// schedules owns the hub's scheduled-jobs directory, state store, dispatch
	// loop, and shared CRUD service; startBackground runs its single goroutine.
	schedules *hubSchedules
	// mcpAuth owns host-local MCP OAuth credentials and detached probe refresh
	// rotations that hub shutdown drains before exit.
	mcpAuth *hubMCPAuthController

	// lastGoodThreads retains each remote source's most recent successful
	// ListThreads result so a transient list failure doesn't blank that
	// source's sessions from the sidebar (which renders a snapshot).
	lastGoodMu      sync.Mutex
	lastGoodThreads map[string][]appwire.Thread // sourceID -> last successful list
	// remoteFetchGeneration invalidates synchronous no-cache tree memoization.
	// Authority metadata itself stays request-owned in navigationSnapshot.
	remoteFetchGeneration atomic.Uint64
	// navigationMetas shares the capture's metas projection across captures
	// whose past index and remote fetch generations have not moved.
	navigationMetas navigationMetasCache
	// liveModels caches raw live /models listings for this server; per-server
	// so another WebServer (different provider config) never shares entries.
	liveModels *modelsCache
	// launchModels caches the evener launch model list per working dir, so a
	// picker open does not re-run `evener launch-check --models` (a live
	// provider listing that takes seconds) every time.
	launchModels *launchModelsCache
	// launchModelsChanged, when set, is told that a background refresh of a
	// cached launch model list landed with a different list, so clients can
	// update a picker that is already showing the old one.
	launchModelsChanged func()
	// background tracks the work goBackground starts so the shutdown path can
	// await it; otherwise a child it runs outlives the hub. backgroundClosed,
	// guarded by backgroundMu, is the gate that keeps a still-open AppWire
	// request or a late roster announcement from Adding while that group is
	// Waited on.
	background       sync.WaitGroup
	backgroundMu     sync.Mutex
	backgroundClosed bool
	// crashRestarts starts sessions whose daemon crashed again.
	crashRestarts *crashRestarter
	// lifetime is the hub run's context. Background work a request or the
	// roster triggers — the launch-model refresh, a crashed session's restart —
	// hangs off it rather than off the request, so shutdown cancels it instead
	// of leaving the child to outlive the hub.
	// runMain overrides the Background default; a WebServer built elsewhere
	// (tests) keeps it.
	lifetime   context.Context
	manifestFS fs.FS

	frontendHash              string
	recoveryStoreErr          error
	deletionStoreErr          error
	transcriptDisplayStoreErr error
	keybindingsStoreErr       error
	creationStoreErr          error
	browserSessions           *hubedge.BrowserSessions
}

var manifestMarshal = json.Marshal

// sourceOnline reports whether a source can currently serve requests. A source
// without an OnlineSource implementation is assumed online, as is an empty ID
// or a server with no source registry.
//
// The fail-open on an unknown non-empty ID is deliberate. The host registry is
// fixed at hub startup (newHubSourceRegistry reads cfg.RemoteHosts once) and the
// remote-thread refresh rewrites each row's Source to the registered source that
// listed it, so ingestion only ever asks about a registered source. An unknown
// ID therefore means "this WebServer was built without that source" — an
// embedder, or a test that seeds the remote cache directly — where the row's
// owner is not offline, only unregistered here; answering false would drop those
// rows from the live set. A host removed from config is unreachable at runtime
// anyway, since config is read once and the cache starts empty.
//
// The ID is trimmed before lookup so a padded source (" host-a ") resolves to
// the registered host instead of missing the registry and fail-opening an
// offline source's rows as live. Only TrimSpace applies: the registry keys the
// controller's own source as "local", so NormalizeDecisionSource's "local" →
// "" mapping would bypass that entry rather than normalize it.
func (s *WebServer) sourceOnline(id string) bool {
	if s.sources == nil {
		return true
	}
	id = strings.TrimSpace(id)
	source, ok := s.sources.Source(id)
	if !ok || source == nil {
		return true
	}
	return sourceIsOnline(source)
}

// sourceIsOnline reports whether a registered source can serve requests now: a
// source that reports no online state (the controller's own) always can.
func sourceIsOnline(source appsource.Source) bool {
	if online, ok := source.(appsource.OnlineSource); ok {
		return online.Online()
	}
	return true
}

// NewWebServer constructs the web server.
func NewWebServer(cfg hubcore.WebConfig) *WebServer {
	return newWebServer(cfg, nil)
}

func newWebServer(cfg hubcore.WebConfig, appwireTrace *appserver.WebSocketTrace) *WebServer {
	var deletionStoreErr error
	if cfg.DeletionStore == nil {
		cfg.DeletionStore, deletionStoreErr = hubcore.NewDeletionStore(cfg.HubStateRoot)
	}
	transcriptDisplayStoreErr := cfg.TranscriptDisplayStoreErr
	if cfg.TranscriptDisplayStore == nil {
		cfg.TranscriptDisplayStore, transcriptDisplayStoreErr = hubcore.NewTranscriptDisplayStore(cfg.HubStateRoot)
	}
	if cfg.SpeechStore == nil && cfg.HubStateRoot != "" && cfg.AuthToken != "" {
		store, err := hubcore.NewSpeechStore(cfg.HubStateRoot)
		if err != nil {
			hubLogFor(cfg).Warn("dictation settings unavailable", "error", err)
		}
		cfg.SpeechStore = store
	}
	keybindingsStoreErr := cfg.KeybindingsStoreErr
	if cfg.KeybindingsStore == nil {
		cfg.KeybindingsStore, keybindingsStoreErr = hubcore.NewKeybindingsStore(cfg.HubStateRoot)
	}
	if cfg.CreationStore == nil && cfg.CreationStoreErr == nil {
		cfg.CreationStore, cfg.CreationStoreErr = hubcore.NewCreationStore(cfg.HubStateRoot)
	}
	// One live host registry shared by every host-dependent surface. An
	// embedder or test that threads none gets a fallback built once here —
	// the same instance the attach, host-management, and admin handlers
	// validate against, so a host added at runtime is never "unknown" to a
	// sibling handler that built its own copy from the configured entries.
	// main.go always threads the live one.
	if cfg.RemoteHostRegistry == nil {
		cfg.RemoteHostRegistry = hostRegistryFromConfig(cfg)
	}
	var web *WebServer
	cfg.RestartCrashed = func(gone hubcore.LiveEntry) {
		web.goBackground(func() { web.crashRestarts.restart(web.lifetime, gone) })
	}
	sources := newHubSourceRegistry(cfg)
	// One resume-lock registry backs both the REST send path (lockForSession)
	// and the RPC auto-resume path (hubThreadResume via cfg), so a resume
	// triggered on either transport serializes a racing resume on the other.
	var recoveryStoreErr error
	if cfg.ResumeLocks == nil {
		if cfg.HubStateRoot == "" {
			// Embedders without a state root explicitly use process-local state.
			cfg.ResumeLocks = hubcore.NewResumeLocks()
		} else {
			cfg.ResumeLocks, recoveryStoreErr = hubcore.NewPersistentResumeLocks(cfg.HubStateRoot)
		}
	}
	// The one *plugins.Manager every plugin surface shares: the plugin CRUD
	// handlers, a launch's plugin-inventory resolution (thread/start,
	// evener/spawn/slashCatalog), and the three background maintenance paths
	// in main_background.go (hubStartUpgrade, seedHubMarketplaces,
	// startHubPluginMaintenance's GC) all reach this same instance instead of
	// each minting its own over a possibly different root (#1780).
	if cfg.PluginManager == nil {
		cfg.PluginManager = plugins.NewManager(cfg.PluginRoot)
	}
	if cfg.ProjectMapCache == nil {
		cfg.ProjectMapCache = hubcore.NewProjectMapCache()
	}
	fHash, _ := frontendDistHash(distFS())
	web = &WebServer{
		cfg:                       cfg,
		sources:                   sources,
		startedAt:                 hubProcessStartedAt,
		lastGoodThreads:           map[string][]appwire.Thread{},
		liveModels:                &modelsCache{},
		launchModels:              &launchModelsCache{entries: map[string]*launchModelsEntry{}, refreshing: map[string]bool{}},
		lifetime:                  context.Background(),
		manifestFS:                assetsRoot(),
		frontendHash:              fHash,
		deletionStoreErr:          deletionStoreErr,
		recoveryStoreErr:          recoveryStoreErr,
		transcriptDisplayStoreErr: transcriptDisplayStoreErr,
		keybindingsStoreErr:       keybindingsStoreErr,
		creationStoreErr:          cfg.CreationStoreErr,
		browserSessions:           hubedge.LoadBrowserSessions(cfg.HubStateRoot, cfg.AuthToken, hubLogFor(cfg)),
	}
	// Transcript-index repairs hang off the server's lifetime like the rest
	// of its background work: construction arms the repair registry with the
	// default lifetime, so a directly constructed server — an embedder or a
	// test building NewWebServer and serving Handler() without runMain —
	// recovers a staled or missing sidecar on its own instead of answering
	// history-failed with no repair anywhere. runMain re-wires with the
	// hub's lifetime context, so shutdown still gates repairs.
	transcriptIndexRepairs.wire(web.lifetime)
	if web.cfg.LiveModels == nil {
		web.cfg.LiveModels = web.fetchLiveModels
	}
	if web.cfg.LaunchModels == nil {
		web.cfg.LaunchModels = web.fetchLaunchModels
	}
	web.crashRestarts = newCrashRestarter(web.cfg, sources)
	web.navigation = newNavigationService(navigationServiceConfig{Source: webNavigationSource{web: web}, SubagentParent: web.navigationSubagentParent, Log: navigationStatsLogFor(web.cfg), historyBytes: web.cfg.NavigationCacheBytes})
	web.navigation.deleteSession = web.sessionDelete
	server, hostAdmin, hostManage, notices, auth, schedules, mcpAuth := newHubAppServerWithNavigationAndTraceAndSchedules(web.cfg, sources, web.navigation, web.resolveTopLevelSessionRef, appwireTrace)
	web.appRPC = server
	web.pairings = newDevicePairings(web.cfg, web.browserSessions.PairDevice)
	web.voice = &voiceService{web: web}
	web.schedules = schedules
	web.mcpAuth = mcpAuth
	context.AfterFunc(server.Lifetime(), web.voice.close)
	// A launch model list a picker was served stale has been refreshed with a
	// different one. evener/auth/updated's no-data form is the broadcast the
	// hub sends when a model listing changes what clients show, and every
	// client re-reads its model list on it. The explicit catalog-only reason
	// distinguishes this publication from a credential or instance change that
	// shares the same empty payload shape: no credential, destination or
	// instance changed here, only what a picker should display.
	const launchModelsChangedReason = "models_changed"
	web.launchModelsChanged = func() {
		server.BroadcastAll(appwire.NotifyEvenerAuthUpdated, appwire.EvenerAuthUpdatedParams{Reason: launchModelsChangedReason})
	}
	web.auth = auth
	web.hostAdmin = hostAdmin
	web.hostManage = hostManage
	web.notices = notices
	// The manager's remove finish phase prunes every per-name store the
	// removal touches; lastGoodThreads lives here, on the web server, so its
	// prune crosses the boundary as a callback wired the same way hostManage
	// itself is: after construction, before the server can serve a remove.
	hostManage.cfg.forgetLastGoodThreads = web.forgetLastGoodThreads
	// The remove commit phase's capture of the rows a tombstone retains reads
	// the same map through its getter: the finish phase's forget drops the
	// rows, so the commit must capture them first, and both seams live here
	// where the map does.
	hostManage.cfg.lastGoodThreads = web.lastGoodThreadsForSource
	// Wired here, after the server exists, rather than inside the
	// constructor: this is the one place that both built cfg.PluginManager
	// and now has a broadcaster to give it.
	wirePluginStoreBroadcast(web.cfg.PluginManager, server)
	registerProjectDeleteHandler(web.appRPC, web)
	registerSessionDeleteHandler(web.appRPC, web.sessionDelete)
	registerSignInHandlers(web.appRPC, web.browserSessions)
	registerMobilePairingHandler(web.appRPC, web.cfg, web.browserSessions)
	registerDevicePairingHandlers(web.appRPC, web.pairings)
	if deletionStoreErr == nil && recoveryStoreErr == nil {
		_ = web.resumeProjectDeletions()
	}
	return web
}

// goBackground runs fn in the server's background group, and reports false once
// waitBackground has closed it.
func (s *WebServer) goBackground(fn func()) bool {
	s.backgroundMu.Lock()
	defer s.backgroundMu.Unlock()
	if s.backgroundClosed {
		return false
	}
	s.background.Go(fn)
	return true
}

// waitBackground closes the gate and blocks until all background work has
// returned. Closing under the same lock goBackground takes is what makes the
// wait safe: once closed is visible, no later caller can Add, so the group is
// never mutated while Waited on.
func (s *WebServer) waitBackground() {
	s.backgroundMu.Lock()
	s.backgroundClosed = true
	s.backgroundMu.Unlock()
	s.background.Wait()
}

// lockForSession returns (creating if necessary) the per-session mutex for
// serializing concurrent resume requests on the same session_id. It shares the
// registry the RPC auto-resume path uses (cfg.ResumeLocks) so the two paths
// serialize against each other.
func (s *WebServer) lockForSession(sessionID string) *hubcore.ResumeMutex {
	if s.cfg.ResumeLocks == nil {
		s.cfg.ResumeLocks = hubcore.NewResumeLocks()
	}
	return s.cfg.ResumeLocks.For(sessionID)
}

// Handler returns the http.Handler with all routes wired and the security
// guard middleware applied.
// validAssetPath short-circuits asset requests whose cleaned path fs.ValidPath
// rejects (e.g. an invalid-UTF-8 byte) to a 404. A bare http.FileServer maps
// the resulting fs.ErrInvalid to a 500; for a static file server a malformed
// path is a not-found, not a server fault.
func validAssetPath(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		if name != "" && !fs.ValidPath(name) {
			http.NotFound(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *WebServer) Handler() http.Handler {
	if s.recoveryStoreErr != nil {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "recovery state unavailable", http.StatusServiceUnavailable)
		})
	}
	mux := http.NewServeMux()

	// Assets — the embedded PWA icons + manifest, auth-exempt per hubedge.
	assetHandler := http.StripPrefix("/assets/", validAssetPath(http.FileServer(http.FS(assetsRoot()))))
	mux.Handle("/assets/", assetHandler)

	// Rewritten SPA's hashed Vite output (same auth-guard wrapping below; hashed
	// filenames are immutable, so aggressive caching is safe).
	mux.Handle("/webassets/", webassetsHandler(distFS()))

	// Same-origin blank shell dockview opens for a popped-out pane (its default
	// popoutUrl). Always registered — inert, and only the SPA's dockview loads
	// it; auth-gated by the guard below.
	mux.HandleFunc("/popout.html", servePopoutShell)

	// PWA manifest — served dynamically (not as a static asset) so start_url can
	// carry the requesting browser's own secret. A home-screen launch on iOS gets
	// its own cookie jar, separate from the browser that installed it, so it
	// joins that browser's session through start_url or it lands on the 401 wall.
	mux.HandleFunc("/manifest.webmanifest", s.handleManifest)

	// App-wire RPC. The edge stamps the cooperative bridge-origin marker onto
	// the connection's request context before accepting, so every handler can
	// read the request's routing origin (component 07, §"Host-routing origin
	// guard").
	mux.HandleFunc("/rpc", s.serveAppWireRPC)

	// Pages
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/s/", s.handleSession)
	mux.HandleFunc("/thread/", s.handleThreadDocument)
	mux.HandleFunc("/new", s.handleIndex)
	mux.HandleFunc("/schedules", s.handleIndex)

	// Document panes — read-only file/markdown viewer framed by a side pane.
	mux.HandleFunc("GET /api/html-displays/{session}/{display}", s.handleHTMLDisplay)
	mux.HandleFunc("/doc/file", s.handleDocFile)
	mux.HandleFunc("/doc/image", s.handleDocImage)

	// Settings
	mux.HandleFunc("/settings", s.handleSettings)
	mux.HandleFunc("/settings/", s.handleSettings)

	// Credentials
	mux.HandleFunc("/credentials", s.handleCredentials)

	// API
	mux.HandleFunc("/api/health", s.handleAPIHealth)
	mux.HandleFunc("/api/debug/subscriptions", s.handleAPIDebugSubscriptions)

	mux.HandleFunc("/auth/", hubedge.HandleAuth(s.browserSessions))
	mux.HandleFunc(hubedge.SignInCodePath, hubedge.HandleSignInCode(s.browserSessions))

	auth := hubedge.AuthGuard(s.browserSessions)
	// Optional opt-in (EVENER_RECORD_HTTP) inbound-request recorder for fuzz-corpus
	// harvesting; identity middleware when unset, so the stack is unchanged.
	record := newHTTPRequestRecorder(s.cfg.HubStateRoot)
	guarded := record(auth(httpsec.CSPMiddleware(mux)))
	voice := s.voice.handler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Voice requests carry scoped credentials and private microphone data.
		// They keep their own authentication boundary outside corpus recording.
		if strings.HasPrefix(r.URL.Path, "/api/voice/") || strings.HasPrefix(r.URL.Path, "/api/speech/") {
			voice.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == "/api/device-pairing" {
			s.pairings.serveHTTP(w, r)
			return
		}
		guarded.ServeHTTP(w, r)
	})
}

// serveAppWireRPC wraps the AppWire edge so a connection presenting the
// cooperative bridge marker is marked remote-originated for every request it
// carries. The marker is read here, at accept time, and stamped into the
// request context the edge derives its per-request handler contexts from, so
// handlers reach it through hostRoutingOrigin rather than by re-reading a
// header. A connection without the marker (the local browser, TUI, or CLI) is
// local-originated.
func (s *WebServer) serveAppWireRPC(w http.ResponseWriter, r *http.Request) {
	if isBridgeOriginRequest(r) {
		r = r.WithContext(withHostRoutingOrigin(r.Context(), hostRoutingOriginBridge))
	}
	s.appRPC.ServeWebSocket(w, r)
}

// handleIndex serves the SPA shell for "/", "/new", and every other page route
// the mux doesn't match more specifically; client-side routing owns the path
// (including the ?dir=/?prompt= spawn pre-fill the SPA reads itself).
func (s *WebServer) handleIndex(w http.ResponseWriter, r *http.Request) {
	serveSPAIndex(w, r, distFS())
}

// handleManifest serves the PWA manifest with the requester's own sign-in link
// as start_url. The manifest file on disk is the template; we only rewrite
// start_url so a standalone (home-screen) launch self-authenticates into its
// own cookie jar instead of hitting the auth wall. When the requester has no
// link (the guard is disabled, say) start_url stays "/". The template's id
// names the installed app, so it stays one app while start_url varies.
func (s *WebServer) handleManifest(w http.ResponseWriter, r *http.Request) {
	manifestFS := s.manifestFS
	if manifestFS == nil {
		manifestFS = assetsRoot()
	}
	raw, err := fs.ReadFile(manifestFS, "manifest.webmanifest")
	if err != nil {
		http.Error(w, "manifest unavailable", http.StatusInternalServerError)
		return
	}
	var manifest map[string]any
	if err := json.Unmarshal(raw, &manifest); err != nil {
		http.Error(w, "manifest malformed", http.StatusInternalServerError)
		return
	}
	if link := s.browserSessions.SignInPath(r); link != "" {
		manifest["start_url"] = link + "?next=" + url.QueryEscape("/")
	}
	out, err := manifestMarshal(manifest)
	if err != nil {
		http.Error(w, "manifest encode failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/manifest+json; charset=utf-8")
	// The link signs its holder in; never let a shared cache hold this response.
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(out)
}

func localAppRef(threadID string) string {
	return appwire.Ref{SourceID: appwire.LocalSourceID, ThreadID: threadID}.String()
}

func appRefFromRouteID(id string) string {
	if ref, err := appwire.ParseRef(id); err == nil {
		return ref.String()
	}
	return localAppRef(id)
}

func isLocalRouteID(id string) bool {
	ref, err := appwire.ParseRef(id)
	if err != nil {
		return identifier.ValidateSessionID(id) == nil
	}
	return ref.SourceID == appwire.LocalSourceID && identifier.ValidateSessionID(ref.ThreadID) == nil
}

func canonicalRouteID(id string) string {
	ref, err := appwire.ParseRef(id)
	if err != nil || ref.SourceID != appwire.LocalSourceID {
		return id
	}
	return ref.ThreadID
}

func splitProviderModel(raw string) (string, string) {
	provider, model, ok := strings.Cut(strings.TrimSpace(raw), "/")
	if !ok {
		return "", strings.TrimSpace(raw)
	}
	return provider, model
}
