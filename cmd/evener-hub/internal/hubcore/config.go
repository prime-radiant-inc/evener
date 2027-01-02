package hubcore

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostops"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/cmd/evener-hub/internal/sshconn"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/credentials"
	"primeradiant.com/evener/internal/daemonprocess"
	"primeradiant.com/evener/internal/launchconfig"
	"primeradiant.com/evener/internal/plugins"
	"primeradiant.com/evener/rendezvous"
)

// RelayLifecycleHooks are optional test seams for relay reads, publication,
// subscription and teardown. They are nil in production and set once via
// WebConfig at construction (never mutated after a relay goroutine starts), so
// each hub server instance carries its own — no shared global, no data race.
type RelayLifecycleHooks struct {
	BeforeReadThread func()
	// ReadThreadFailure is a test-only seam that fails a relay read with the
	// returned error before it reaches the source. Production leaves it nil.
	ReadThreadFailure          func(context.Context, appwire.ThreadReadParams) error
	IdleExit                   func(threadID string)
	AfterIdleDelete            func(threadID string)
	RetryWait                  func(context.Context, time.Duration) error
	AfterPlaceholder           func(threadID string)
	AfterReady                 func(threadID string)
	BeforeExistingRegistration func(threadID string)
	RegisterSubscription       func(context.Context, string, bool) bool
	BeforeSupervisor           func(threadID string)
	BeforeLaunchCommit         func(threadID string)
	BeforeCanonicalPublish     func(relayKey string, notification appwire.Notification)
	AfterCanonicalPublishEntry func(relayKey string, notification appwire.Notification)
}

// WebConfig is everything the web server needs.
type WebConfig struct {
	HubAddr                   string
	LocalHostName             string                   // this hub machine's hostname; empty falls back to "this host" in the picker
	HubName                   string                   // hub.toml's hub_name; blank means the hostname names the hub
	AuthToken                 string                   // capability token gating every non-exempt route
	PublicURL                 string                   // optional external origin used for mobile pairing QR codes
	HubStateRoot              string                   // root of hub-level machine state (auth-token, index.db, deletions/); defaults to cmdutil.DefaultStateRoot()
	MCPOAuthStoreRoot         string                   // host-local MCP OAuth credential store root resolved by the hub before launch-env overlays and carried to spawned sessions
	MCPOAuthHTTPClient        *http.Client             // optional HTTP client for hub-hosted MCP OAuth discovery, token, and probe calls; nil uses the default 30s client
	AuthHTTPClient            *http.Client             // optional HTTP client for provider OAuth/device requests; nil uses the auth config timeout client
	AuthNow                   func() time.Time         // optional clock for auth flows and device polling; nil uses time.Now
	LaunchConfigRoot          string                   // root of the layered launch config (launch.toml, projects/<id>/{launch.toml,meta.toml}); user-editable, so distinct from HubStateRoot — defaults to userdirs.DefaultConfigRoot() when empty
	UserConfigRoot            string                   // host user config root holding the personal AGENTS.md; EVENER_LAUNCH_CONFIG_ROOT does not move it
	NoLaunchConfigUserLayer   bool                     // LaunchConfigRoot is explicitly empty (EVENER_LAUNCH_CONFIG_ROOT=""): apply no user-level launch layer and never fall back to the default root
	MachineRoots              []string                 // the hub's own machine's project roots (hub.toml's top-level roots), reported in ServerInfo so a client can show them beside a host's; nil means none
	TranscriptDisplayStore    *TranscriptDisplayStore  // hub-authoritative Desktop/Mobile transcript-display defaults; nil → load from HubStateRoot
	TranscriptDisplayStoreErr error                    // diagnostic returned while loading the injected store; retained for startup diagnostics
	SpeechStore               *SpeechStore             // Hub-wide dictation selection; nil → load from HubStateRoot
	KeybindingsStore          *KeybindingsStore        // hub-authoritative user keybinding overrides; nil → load from HubStateRoot
	KeybindingsStoreErr       error                    // diagnostic returned while loading the injected store; retained for startup diagnostics
	CreationStore             *CreationStore           // durable thread/start idempotency journal; nil → load from HubStateRoot
	CreationStoreErr          error                    // diagnostic returned while loading the injected store; retained for startup diagnostics
	DaemonProcesses           daemonprocess.Controller // nil selects verified native process operations
	RunDir                    string                   // run directory where rendezvous files live
	SpawnTimeout              time.Duration            // how long the Hub waits for a spawned daemon to report ready; surfaced in settings
	DaemonIdleTimeout         time.Duration            // configured idle-retirement deadline the Hub passes to spawned daemons; surfaced in settings
	PeerMessaging             bool                     // whether sessions on this hub may list and message each other
	PastIndexPath             string                   // path to the searchable past-index mirror, for display in settings
	Roster                    *Roster
	Past                      *PastIndex
	// ProjectMapCache memoizes guarded project resolution across every hub
	// path that resolves a local working directory — navigation captures and
	// thread/list fan-outs — so they share one guarded answer set. Production
	// builds exactly one, in the startup WebConfig; NewWebServer defaults a
	// nil field to a fresh cache for literal-constructed servers.
	ProjectMapCache *ProjectMapCache
	Spawner         Spawner // optional; nil disables spawn
	// AvailabilityProbe checks the selected runtime's launch-check capability
	// before a hub availability write. Nil means no process runtime.
	AvailabilityProbe func(context.Context) (bool, error)
	ResumeLocks       *ResumeLocks   // shared session ownership and recovery authority; web construction loads from HubStateRoot when nil
	DeletionStore     *DeletionStore // host-authoritative deletion fences; production persists this under HubStateRoot
	PastPerPage       int            // past_results_per_page for Settings, independent of search limits
	// NavigationCacheBytes is the byte budget for the navigation delta
	// history; zero uses the service default (64 MiB).
	NavigationCacheBytes int64
	StateDir             string             // root of the projects/<sha> state directory; needed for ForkSession
	CredsStore           *credentials.Store // credentials store; passed to auth controller
	PluginDirs           []string           // explicit plugin dirs; when empty, default to ~/.config/evener/plugins/*
	PluginRoot           string             // internal/plugins.Manager store root; "" → plugins.DefaultRoot() (~/.config/evener/plugins). Distinct from PluginDirs above: this is the marketplace/install registry root, not the explicit --plugin-dir scan list. Tests/sandboxes point this inside their own temp root so plugin/marketplace mutations never touch the real store.
	// PluginManager, when set, is the hub's own already-wired *plugins.Manager
	// for PluginRoot — constructed once per server by newWebServer, so the
	// appRPC server and every consumer reached through it (the plugin CRUD
	// handlers, a launch's plugin-inventory resolution via hubResolvePlugins,
	// and the three background maintenance paths in main_background.go:
	// hubStartUpgrade, seedHubMarketplaces, startHubPluginMaintenance's GC)
	// reaches the same Manager instead of a second, unwired one over a
	// possibly different root. Each WebConfig value carries its own — never a
	// package global — so two servers in one process never answer for each
	// other. nil falls back to a fresh plugins.NewManager(PluginRoot); every
	// test that never builds a server leaves this nil and gets that fallback.
	PluginManager       *plugins.Manager
	MCPConfigPath       string            // explicit session-local MCP config file the settings overview probes in addition to the discovered layers; a missing file is the empty state
	MCPDiscoveryDir     string            // working directory whose project layer (.evener/mcp.json at its git root) the settings overview merges; empty uses the process working directory
	Registry            *ProviderRegistry // live provider registry; the instance, auth, credential-test and model surfaces all read it
	ProvidersConfigPath string            // path to providers.toml; the instances pane is its only writer
	CredentialsPath     string            // path to credentials.toml; handed to every spawned child as EVENER_CREDENTIALS_CONFIG
	NoUserLayer         bool              // EVENER_PROVIDERS_CONFIG is present and empty: no user layer at all (spec §10). A file that fails to load adds to this per call; it is not folded in here.
	APILogDefault       bool              // hub.toml api_log floor for hub-spawned daemons; applied when no launch layer sets api_log

	Archive     *ArchiveStore     // archive decision store; nil when not configured (tree uses empty decisions)
	Favorite    *FavoriteStore    // favorite decision store; nil when not configured
	PinSections *PinSectionStore  // named pin-section store; nil when not configured
	SessionSeen *SessionSeenStore // per-session seen-through markers (S4); nil when not configured
	HubID       string            // this hub's durable nonsecret peer identity from HubIdentityStore; empty disables session-tools bindings
	// MessageSearch is the message-text search index (S14); nil when it is not
	// configured or search.db could not be opened, and search then finds
	// sessions by title and prompt only.
	MessageSearch *MessageSearch

	Inputs *InputsVersion // shared inputs-version counter; nil in tests (revision treats as version 0)

	// RemoteThreadCache holds the last-refreshed remote-source thread list so
	// the tree read path never blocks on a network hop. Nil in tests, which
	// fall back to the old synchronous walk (see remoteThreadFetch).
	RemoteThreadCache *RemoteThreadCache

	// RemoteHosts are the validated [[hosts]] entries (component 03) in
	// config order. newHubSourceRegistry registers one
	// appsource.RemoteHubSource per entry.
	RemoteHosts []hostreg.Host
	// RemoteHostRegistry is the controller's live host registry: the one
	// *hostreg.Registry the SSH manager dials through (sshconn.New), the
	// attach handler validates against, and the host-management surface
	// (evener/host/add|list|status|remove|update) mutates — one shared instance, so
	// a host added at runtime is attachable without a restart. nil (tests,
	// embedders) makes the constructors' fallback build one registry and
	// share it across every surface: the SSH manager's own registry when a
	// manager is threaded (the instance its dial paths and AddHost/RemoveHost
	// mutate), else a fresh one built from RemoteHosts.
	RemoteHostRegistry *hostreg.Registry
	// RemoteHostSSHManager owns the live SSH channels for the configured
	// hosts. The host-management surface wires it in so Remove tears the
	// removed host's channel down through the manager's atomic RemoveHost
	// rather than leaving a supervisor or channel behind. nil leaves
	// host-management removal without channel teardown (tests).
	RemoteHostSSHManager *sshconn.Manager
	// RemoteHostConfigPath is the selected hub.toml path. The host-management
	// surface rewrites this file in place — machine-managed, with the banner of
	// registry spec 08 §6 — so UI-added and UI-edited hosts live in it; empty
	// disables host persistence (the surface stays memory-only).
	RemoteHostConfigPath string
	// RemoteHostOpsStore is the operation store: the home of the host-management
	// surface's machine records (identities, receipts, tombstones, teardown
	// repair), of the operation and token state, and of the per-host boundary
	// mirror. Nil with no open error (tests, embedders) keeps
	// the machine records in hub.toml's reserved sections and disables the
	// operation surfaces.
	RemoteHostOpsStore *hostops.Store
	// RemoteHostOpsOpenErr explains why the configured store did not open.
	// The hosts in hub.toml keep serving until a restart restores mutations.
	RemoteHostOpsOpenErr error
	// RemoteHostRecordsUnreadable marks a hub whose startup could not read the
	// record sections an earlier build left in hub.toml, so its registry was
	// built without the persisted identities. Nothing is settled or moved from
	// that registry, and host changes pause.
	RemoteHostRecordsUnreadable bool
	// RemoteHostClient returns an attached, initialized AppWire client for a
	// remote host, attaching over SSH on first use (component 04). nil
	// disables remote hosts (tests).
	RemoteHostClient func(ctx context.Context, host string) (*appwire.Client, error)
	// RemoteHostClientIfAttached returns the current attached AppWire client for
	// a remote host ONLY while a live channel is installed, without dialing
	// (component 04's Manager.ClientIfAttached). The non-explicit read paths —
	// every RemoteHubSource call, the empty-filter thread/list fan-out, and the
	// background snapshot — resolve through this seam rather than
	// RemoteHostClient, so none can eagerly attach a dormant host or re-dial one
	// that dropped. nil leaves those paths on the dialing RemoteHostClient
	// (tests).
	RemoteHostClientIfAttached func(host string) (*appwire.Client, bool)
	// RemoteHostFacts returns the component-04 preflight facts (protocol
	// version, hub version, OS/arch, advertised features) for the AppWire
	// connection behind client, the exact generation attach dialed. An
	// implementation must answer from that same generation rather than racing a
	// reconnect: it reads one sshconn.Manager.ChannelIfAttached value and
	// refuses (a typed SessionUnavailable) when that channel's client is not
	// client. nil leaves the preflight-owned fields zero-valued (tests).
	RemoteHostFacts func(ctx context.Context, host string, client *appwire.Client) (appsource.HostFacts, error)
	// RemoteHostHandshake returns the attach handshake facts (ProtocolVersion,
	// ServerInfo, SourceID, Features) captured when a remote host's channel
	// attached, ONLY while a live channel is installed, without dialing. In
	// production it is a closure over component 04's Manager.ChannelIfAttached
	// with the client-identity guard at the call site. It takes client — the
	// exact generation attach dialed — and reports false when the installed
	// channel is a different one. nil leaves those fields zero-valued (tests).
	RemoteHostHandshake func(host string, client *appwire.Client) (appwire.InitializeResponse, bool)
	// RemoteHostOnline reports whether the controller's channel to host is
	// currently attached (component 06). Nil leaves every remote host online
	// (tests).
	RemoteHostOnline func(host string) bool
	// RemoteHostPlanFacts refreshes one host's preflight facts for
	// evener/host/plan (deploy pipeline 08b §6 step 1): the ungated refresh a
	// plan is built from, on the attached channel. The returned CapturedAt must
	// be the instant the facts were actually read — the plan's freshness term
	// and the minted token's deadline both measure from it (§3). An error is the
	// no-token `refresh-failed` arm, whatever its cause. Nil leaves the hub with
	// no facts seam: a plan then refuses `refresh-failed` rather than minting
	// from facts nothing read.
	RemoteHostPlanFacts func(ctx context.Context, host hostreg.Host) (HostPlanFacts, error)
	// RemoteHostPlanProbe probes one host's running state for evener/host/plan
	// (§6 step 2): the gated running read over the attach bridge, given the
	// client this plan resolved for the host's live channel. An error that
	// reports the remote predates the deploy pipeline's running handler is the
	// no-token `handler-absent` arm; any other error is `probe-failed`. Nil
	// leaves the hub with no probe seam — the honest state until
	// evener/host/running ships — so a plan refuses `handler-absent`.
	// epoch is the caller's durable probe epoch, presented on the wire (never a
	// default, never absent).
	RemoteHostPlanProbe func(ctx context.Context, host hostreg.Host, client *appwire.Client, epoch appwire.FencingEpoch) (HostRuntimeProbe, error)
	// HostProbeTimeout bounds one evener/host/running round trip in the plan's
	// gated probe (deploy pipeline 08b §6 step 2: "deadline-bounded with an
	// explicit owner-adjustable probe timeout"). Zero takes
	// DefaultHostProbeTimeout.
	HostProbeTimeout time.Duration
	// HostMinFreeSpaceBytes is the owner-set minimum-free-space knob the
	// serving hub's running-health predicate checks its durable state roots
	// against (deploy pipeline 08b §10): below it the hub reports unhealthy
	// without running the write probe. Zero takes DefaultHostMinFreeSpaceBytes.
	HostMinFreeSpaceBytes int64
	// HostTombstoneRetention is the host-record tombstone retention period; a
	// non-positive value takes the hub package's documented default.
	HostTombstoneRetention time.Duration
	// HostRemnantFence reports the open teardown remnant fencing a host name, if
	// one does (registry spec 08 §6). It is installed by the host-management
	// manager at construction (the manager owns the durable remnant records) and
	// consulted by the attach path before any dial: an open remnant fences the
	// name host-wide, so "attach (`attachUnderGate` reattach/attach-first and the
	// Connect path) refuses the same way" as every other lifecycle path. Nil
	// answers "no remnant".
	HostRemnantFence func(name string) (string, bool)
	// ForgetAttachedHost drops the durable startup-reconnect record for name
	// once a host change retires its registration. It is installed by buildWeb
	// over the attached-host persister; nil leaves the record in place (tests,
	// embedders without one).
	ForgetAttachedHost func(name string)
	// HubBootID identifies this controller process incarnation for the durable
	// probe epochs evener/host/plan persists (deploy pipeline 08b §6 step 2).
	// Empty disables probe-epoch persistence, and a plan refuses `probe-failed`
	// rather than probing without a durable epoch.
	HubBootID string
	// HubProcessStart is when this hub process started, reported as
	// evener/host/running's processStartTime when non-zero (deploy pipeline 08b
	// §10: "present exactly when the serving hub knows its own process start
	// time"). The zero value leaves the field absent.
	HubProcessStart time.Time

	// PokeAttention nudges the hub's attention watcher to recompute
	// immediately (e.g. after an archive decision changes tier eligibility)
	// instead of waiting for its next tick. Nil when the watcher isn't wired
	// (e.g. in tests that construct a WebServer directly).
	PokeAttention func()

	// ScratchReconcile asks for a pass that removes the scratch of every
	// archived session whose daemon is not running, off the caller's path.
	// Nil when not wired (e.g. in tests that construct a WebServer directly).
	ScratchReconcile func()

	// ReapSessionJobs ends the surviving background shell job process groups of
	// a session whose owning daemon is gone and of the delegate sessions under
	// it, skipping every session the predicate names as one a daemon has taken
	// back, and reports how many groups it signaled (see
	// agent.ReapSessionBackgroundJobs). Nil when not wired.
	ReapSessionJobs func(stateDir, sessionID string, skip func(sessionID string) bool) int

	// ResumeKilledSessionsOnBoot opts into unattended re-execution of turns
	// interrupted mid-flight when a daemon died (hub.toml resume_killed_sessions_on_boot).
	ResumeKilledSessionsOnBoot bool

	// RestartCrashed starts the session of a daemon that has left for good
	// again when it crashed with accepted input still to run, off the caller's
	// path. The web server sets it; nil in a config that never met one.
	RestartCrashed func(gone LiveEntry)

	RelayHooks RelayLifecycleHooks // test-only relay lifecycle seams; nil in production

	// Log receives the hub's operational log lines. Nil writes them to
	// stderr with the "[hub] " prefix.
	Log *slog.Logger

	// Sandbox seams. Each is nil in production (the real implementation runs);
	// a fuzz/test sandbox sets them so the matching handler runs without
	// shelling out, hitting the network, or mutating the real filesystem. These
	// are the escapes a read-only harness cannot drive: the git-head AppWire
	// method, the live-provider model query, and the directory creator. See
	// cmd/evener-hub's sandbox_test.go.
	ResolveGitHead   func(ctx context.Context, dir string) (string, error) // nil → real `git`
	ResolveGitOrigin func(ctx context.Context, dir string) (string, error) // nil → real `git`
	LiveModels       func(ctx context.Context) []appwire.ModelDescriptor   // nil → real provider query
	// LaunchModels serves the evener launch model list for a working directory
	// ("" = unscoped). nil → the configured spawner is asked directly, which
	// spawns `evener launch-check --models` on every call. The hub wires its
	// cached loader so a model picker open does not re-run that live listing.
	LaunchModels func(ctx context.Context, workingDir string, refresh bool) (appwire.ModelListResponse, error)
	MkdirAll     func(path string, perm os.FileMode) error // nil → os.MkdirAll

	// MobileInterfaceAddrs supplies the Hub interfaces for automatic pairing.
	// nil uses net.InterfaceAddrs.
	MobileInterfaceAddrs func() ([]net.Addr, error)
	// MobileRouteAddrs supplies the local addresses used by outbound routes.
	// nil asks the OS through UDP sockets without sending packets.
	MobileRouteAddrs func() []netip.Addr
}

// CreationIdempotencyAvailable reports whether the creation store opened cleanly
// and can accept keyed thread/start and thread/fork mutations.
func (c WebConfig) CreationIdempotencyAvailable() bool {
	return c.CreationStore != nil && c.CreationStoreErr == nil
}

// Spawner forks a evener serve subprocess and waits for its rendezvous file to appear.
// Returns the discovered Entry on success.
type Spawner interface {
	Spawn(ctx context.Context, req SpawnRequest) (rendezvous.Entry, error)
	Resume(ctx context.Context, req ResumeRequest) (rendezvous.Entry, error)
}

// SpawnRequest carries the per-spawn knobs passed directly from the caller.
type SpawnRequest struct {
	ACPHarness    string
	ConfigOptions []appwire.HarnessConfigOptionChoice // initial ACP harness config option values, forwarded to the child serve process
	Project       identifier.Project
	Resolved      launchconfig.Resolved
	WorkingDir    string
	StateDir      string
	RunDir        string
	PluginRoot    string // internal/plugins.Manager root handed to the child serve process; "" keeps the child's default root resolution
	AgentsDocPath string // personal AGENTS.md handed to the child serve process; "" lets the child resolve it from its own environment
	AppReplaySize int
	Env           []string // populated by ToEnv during Spawn
	Provider      string   // instance the launch selected; gated against the registry before spawning
	// Manager starts this session as a Manager. Assigned from the start request,
	// never from launch config, and persisted by the daemon with the session.
	Manager        bool
	ProjectManager bool
}

// ResumeRequest carries the resolved state needed to resume a saved session.
type ResumeRequest struct {
	ACPHarness    string
	Project       identifier.Project
	SessionID     string
	WorkingDir    string
	StateDir      string
	Resolved      launchconfig.Resolved
	RunDir        string
	AgentsDocPath string // personal AGENTS.md handed to the child serve process; "" lets the child resolve it from its own environment
	AppReplaySize int
	Env           []string // populated by ToEnv during Resume
	Provider      string   // instance the launch selected; gated against the registry before spawning
	// ModelOverride is the qualified "provider/model" an explicit pick resumes
	// the session on: the resumed daemon starts with it. Empty keeps the model
	// the session persisted; Resolved.Effective.Model stays a historical
	// reconstruction that buildResumeArgs strips from the child's arguments,
	// so only this field names a model the resume launches with.
	ModelOverride string

	// CompletionOwned is set only by explicit thread/resume. Automatic resume
	// retains the configured startup budget; explicit restore awaits readiness,
	// child exit, or caller/Stop cancellation instead of guessing its duration.
	CompletionOwned bool
	ActiveResume    *ActiveResume // hub-owned launch lifetime; never serialized on AppWire
	// PendingLaunch is the per-session in-flight claim this launch owns. The
	// spawner settles it when the child registers, dies, or is reaped, unless it
	// has handed the child to a detached supervisor first. Never serialized.
	PendingLaunch *PendingLaunch
	// Caller is the request context exactly as it arrived, before registration
	// replaced it with the launch's cancellable context. A launch may keep its
	// child alive only when THIS context ended; Force Stop cancels the launch
	// context too, and a deliberate stop must still reap the child. Nil when the
	// launcher has no caller context to offer.
	Caller context.Context
}
