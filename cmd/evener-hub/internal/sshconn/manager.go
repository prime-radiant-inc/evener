package sshconn

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/buildinfo"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostops"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/execsupport/syncio"
)

// State is a channel lifecycle state. 04a's chain is
// disconnected -> preflighting -> attaching -> attached -> reconnecting; Close
// is terminal. The deploying/restarting states belong to 04b.
type State string

const (
	StateDisconnected State = "disconnected"
	StatePreflighting State = "preflighting"
	StateDeploying    State = "deploying"
	StateRestarting   State = "restarting"
	StateAttaching    State = "attaching"
	StateAttached     State = "attached"
	StateReconnecting State = "reconnecting"
)

// EventKind classifies lifecycle events a manager emits.
type EventKind string

const (
	// EventState reports an intermediate transition (preflighting, attaching,
	// reconnecting, disconnected).
	EventState EventKind = "state"
	// EventAttached reports a usable channel for Host.
	EventAttached EventKind = "attached"
	// EventDetached reports that Host's channel went away; the manager is
	// reconnecting (or has given up, signaled by a following EventFailed plus
	// the disconnected state).
	EventDetached EventKind = "detached"
	// EventFailed reports a terminal attach failure for Host.
	EventFailed EventKind = "failed"
)

// Event is one lifecycle notification. Component 05 listens for EventAttached
// and EventDetached to add/remove the corresponding appsource.Source.
type Event struct {
	Host  string
	Kind  EventKind
	State State
	Err   error
	// Generation and IncarnationID identify the registration an EventAttached
	// was built from; consumers persist the pair. They are zero on every other
	// event kind.
	Generation    uint64
	IncarnationID string
}

// Options configures a Manager. The zero value is usable: exec runner, ssh to
// stderr, default timeouts, and a default backoff.
type Options struct {
	// Runner is the process seam; nil uses the production execRunner.
	Runner Runner
	// Stderr is the ssh diagnostic sink; nil uses os.Stderr. Every attach's ssh
	// child copies its stderr on its own goroutine, and each attach builds its own
	// diagSink over this one writer, so the manager serializes the copies: a
	// caller may pass a writer that is not safe for concurrent use.
	Stderr io.Writer
	// Logger, when set, receives lifecycle log lines.
	Logger func(format string, args ...any)

	ConnectTimeout      time.Duration
	ServerAliveInterval time.Duration
	ServerAliveCountMax int

	// ClientName/ClientVersion are reported in the AppWire initialize
	// handshake. Defaults: "evener-hub" and buildinfo.Version().
	ClientName    string
	ClientVersion string
	// SessionToolsHubID is this hub's persisted nonsecret ID. On every attach,
	// the connection owner identifies before publishing the channel. A bearer
	// token authenticates the route, not the particular peer ID.
	SessionToolsHubID string

	// BackoffBase/BackoffMax bound the reconnect delay. Defaults 500ms / 30s.
	BackoffBase time.Duration
	BackoffMax  time.Duration

	// OnEvent, when set, is called synchronously for every lifecycle event with
	// the per-host lock held. Holding it is deliberate: it is what orders a
	// Detached before any Attached that follows it for the same host. It also
	// means a callback must not call back into Manager — Ensure takes the same
	// non-reentrant lock and would deadlock. Record state, or hand the work to
	// another goroutine and call Ensure from there.
	OnEvent func(Event)

	// BuildBinary cross-compiles the controller's own tree for goos/goarch into
	// the absolute path out, stamping the same buildinfo ldflags this process
	// carries. nil uses the production localBuild (a real `go build`); tests
	// inject a fake so no build runs.
	BuildBinary func(ctx context.Context, goos, goarch, out string) error

	// BuildSource is the filesystem path of the evener checkout the production
	// builder cross-compiles from. It must be explicit: an installed hub cannot
	// locate its own source reliably, and guessing — walking the working
	// directory or runtime.Caller frames — can silently build an unrelated or
	// ancestor checkout that declares the same module path. Empty means no
	// source is configured and the production builder fails with a clear error
	// instead of deploying whatever tree happens to be nearby. Ignored when
	// BuildBinary is set.
	BuildSource string

	// OwnExecutable, when set, records that BuildBinary serves this controller's
	// own executable — the hub's default deploy source, adopted without a flag —
	// rather than an operator-named artifact or a compile of a checkout. It
	// changes exactly one decision: a dirty controller (a "<sha>-dirty" build)
	// refuses every other deploy source terminally (ErrControllerDirty), because
	// none of them can be proven to be this controller's build — a checkout
	// cannot be reproduced, and a "<sha>-dirty" label is not an identity (another
	// dirty tree at the same commit reports it too, so neither the pre-push
	// checks nor the post-deploy version comparison could tell an
	// operator-supplied artifact apart from a foreign one). The controller's own
	// executable is exempt because the caller — the hub's default-adoption path —
	// declares those bytes ARE this controller's build. That declaration is the
	// whole of the guarantee: the file is read at deploy time, so a hub whose
	// executable was replaced under it deploys the replacement — a cross-commit
	// one is caught after the push (ErrDeployUnstamped; the host reports a
	// version this controller did not stamp), and a same-commit dirty variant is
	// the documented, accepted residual (see the hub's ownExecutableBuild). The
	// artifact's identity is still judged where it can be: the push re-reads
	// it (evener identity and host target) before staging, and the on-host launch
	// contract re-read after the deploy is compared against this controller
	// (ErrDeployUnstamped).
	OwnExecutable bool

	// OwnExecutableDrifted reports whether the exact canonical file that
	// OwnExecutable will stage during push has drifted from the running
	// controller, allowing Plan to judge the staged artifact independently of
	// symlink-repointed launch entrypoints.
	OwnExecutableDrifted func() bool

	// CheckChannelTip resolves a published channel's current tip commit on this
	// controller. Ensure's installer fallback uses it on a mutable published
	// channel (the snapshot channel) so the commit install.sh fetched is
	// verified against the channel's published metadata instead of being
	// refused as unverifiable when the tip has moved past this controller.
	// Nil leaves a moved tip unverified, keeping the strict refusal.
	CheckChannelTip func(ctx context.Context, channel string) (string, error)

	// DeployArtifactTarget reads the current GOOS/GOARCH of a fixed artifact
	// supplied through BuildBinary (an operator's -deploy-binary) at plan time,
	// so replacing the artifact on disk takes effect without restarting the
	// controller. Ignored for OwnExecutable and BuildSource.
	DeployArtifactTarget func() (goos, goarch string)

	// DeployDisabled, when set, turns deploying off for this whole Manager: no
	// push and no installer fallback, so a release or snapshot controller cannot
	// quietly install a published artifact on a host either. canDeploy reports
	// false (the decision ladder never deploys, and a host that needs a build is
	// left on its own exactly as with no deploy source), and every deploy that
	// still reaches deploy — the explicit host-deploy operation — is refused
	// terminally (ErrDeployDisabled) with DeployHelp's remedy. It is the hub's
	// -no-deploy.
	DeployDisabled bool

	// DeployHelp is the remedy clause the refusals that have nothing to install
	// append: the missing-executable preflight refusal and the installer fallbacks.
	// An embedder with its own CLI fills in the flags an operator must set; sshconn
	// is a library and must not learn those names, so they arrive through this field
	// rather than being written here. Empty falls back to the library's own sentence
	// ("set Options.BuildSource"), which is the right text for an embedder that has
	// no flags to name and keeps the refusal byte-for-byte what it was.
	DeployHelp string

	// EnsureDeploy, when set, records one Ensure-triggered deploy as a durable
	// operation (deploy pipeline 08b §6: "Ensure-triggered operations are
	// durable fenced operations"). It is called with the host's per-host gate
	// already held and before any remote write of the deploy step; a non-nil
	// error means no durable record could be persisted, so nothing may be
	// launched (persisted-before-launch) and the deploy refuses. The returned
	// finish records the step's outcome. Nil leaves the deploy unrecorded,
	// which is only correct for a hub with no operation store wired (tests,
	// embedders).
	EnsureDeploy EnsureDeployHook

	// HubListenAddr is the optional server-listener override for fresh bootstrap.
	// A host entry may override it with Addr. Attachment discovers the selected
	// instance remotely and never consumes this value. Existing selected owners
	// retain their service/argv/environment listener intent.
	HubListenAddr string

	// Test seams.
	sleep                     func(context.Context, time.Duration) error
	jitter                    func(time.Duration) time.Duration
	initializeTimeout         time.Duration
	attemptTimeout            time.Duration
	deployTimeout             time.Duration
	controllerVersionOverride string
	// afterPublish, when set, runs under the host lock immediately after a
	// successful publishChannel and before the post-publish validation, on both
	// the Ensure and the reconnect paths. Tests use it to drop the just-published
	// channel deterministically.
	afterPublish func(name string, ch *Channel)
	// beforeHostGate, when set, runs at the top of Ensure, before the caller waits
	// for the host gate. Tests use it to establish, without a sleep, that one
	// contender has reached a gate the test holds before another one does.
	beforeHostGate func(name string)
	// beforeUpdateHostSwap, when set, runs inside UpdateHost's gate hold after the
	// retired channel's teardown and before the registry Update. That is exactly
	// the window a gate-free reader would see: the retired channel is already
	// unmapped while the registry still holds the pre-edit entry. Tests use it to
	// drive a directly driven registry insert into the teardown/Update window, so
	// an update can be observed swapping an entry it did not capture, and to
	// assert the state a gate-free row build would observe in that window.
	beforeUpdateHostSwap func(name string)
	// AfterUpdateHostSwap, when set, runs inside UpdateHost's gate hold after a
	// successful registry swap and after the onRetire hook, immediately before the
	// gate is released. That is the window a caller's next read sits in once the
	// swap is committed: the registry already holds the new entry and the retired
	// identity is retired, but no concurrent attach can have started, because the
	// gate this call still holds is the one Ensure and a supervisor contend for.
	// Tests use it to interleave a directly driven registry change — the only
	// writer that can race the gate-free finish-phase reread — into the window
	// between a committed swap and the caller's next read, without a sleep. It is
	// never run on a refusal: there is no committed swap to observe then. Unlike
	// the seams above it is exported, because the hub package's own tests (which
	// drive this Manager through Options) must install it just as they install
	// Runner and OnEvent.
	AfterUpdateHostSwap func(name string)
	// beforeSuperviseGate, when set, runs in a host's supervisor after it observes
	// the link drop and before it contends for the host gate. Tests use it to park
	// a dropped channel's supervisor, so a concurrent Ensure's retire-and-attach
	// interleaving is exact rather than a race the sleep had to bias.
	beforeSuperviseGate func(name string, ch *Channel)
	// superviseExited, when set, runs after a supervisor goroutine has returned
	// and released any gate it held. Tests use it to observe "the supervisor
	// stood down" instead of sleeping long enough to hope it did.
	superviseExited func(name string)
	// beforeSuperviseClear, when set, runs in a supervisor's teardown while the
	// teardown holds the manager mutex, after its loop has deregistered and
	// before the channel's supervision mark is cleared. Tests use it to park a
	// teardown at that decision point, so an attach handoff's supervision
	// question interleaves with it exactly instead of racing the window
	// between the two.
	beforeSuperviseClear func(name string, ch *Channel)
	// beforeSuperviseStart, when set, runs in startSupervise before it contends
	// for the manager mutex, i.e. before its supervision decision. Tests use it
	// to park supervisor start attempts at that point, so two handoffs' starts
	// interleave exactly rather than racing.
	beforeSuperviseStart func(name string, ch *Channel)
	// afterChildExit, when set, runs in the child-wait goroutine once the exited
	// SSH child's exit edge has been published. Tests use it to inspect, without
	// a sleep or a scheduling race, what a consumer could observe at the moment
	// the reaping is announced: a channel whose process has exited must never be
	// reported live by ClientIfAttached/installedLiveChannel.
	afterChildExit func(name string, ch *Channel)
}

func (o Options) runner() Runner {
	if o.Runner != nil {
		return o.Runner
	}
	return execRunner{}
}

func (o Options) stderr() io.Writer {
	if o.Stderr != nil {
		return o.Stderr
	}
	return os.Stderr
}

func (o Options) clientName() string {
	if o.ClientName != "" {
		return o.ClientName
	}
	return "evener-hub"
}

func (o Options) clientVersion() string {
	if o.ClientVersion != "" {
		return o.ClientVersion
	}
	return buildinfo.Version()
}

// controllerVersion is this controller's build identity, used when verifying
// a deployment and reporting build differences. It does not gate Connect.
func (o Options) controllerVersion() string {
	if o.controllerVersionOverride != "" {
		return o.controllerVersionOverride
	}
	return buildinfo.Version()
}

func (o Options) backoffBase() time.Duration {
	if o.BackoffBase > 0 {
		return o.BackoffBase
	}
	return 500 * time.Millisecond
}

func (o Options) backoffMax() time.Duration {
	if o.BackoffMax > 0 {
		return o.BackoffMax
	}
	return 30 * time.Second
}

func (o Options) initTimeout() time.Duration {
	if o.initializeTimeout > 0 {
		return o.initializeTimeout
	}
	return 30 * time.Second
}

// attemptLimit bounds the preflight phase of one ensureOnce attempt. Without it
// an attempt inherits a context that lives until Close, so a single remote
// command that never returns would hold the host's lock indefinitely and stall
// every later reconnect and Ensure for that host. The default covers four
// preflight round trips. It deliberately does NOT bound the deploy/restart
// phase, which has its own, longer deployLimit: a cold cross-compile can take
// minutes and must not be killed by a budget tuned to preflight.
func (o Options) attemptLimit() time.Duration {
	if o.attemptTimeout > 0 {
		return o.attemptTimeout
	}
	return saturatingAdd(saturatingMul(o.connectTimeout(), 4), o.initTimeout())
}

// maxDuration is the largest representable time.Duration. The exported duration
// options can be set arbitrarily close to it, so the arithmetic that derives an
// attempt limit or a reconnect delay saturates instead of wrapping: a wrapped
// duration is negative, and a negative timeout or delay fires immediately —
// a tight reconnect loop rather than the bounded wait the option asked for.
const maxDuration = time.Duration(math.MaxInt64)

// saturatingAdd returns a+b, clamped to maxDuration when the sum would
// overflow. a is non-negative; b must be as well.
func saturatingAdd(a, b time.Duration) time.Duration {
	if b > 0 && a > maxDuration-b {
		return maxDuration
	}
	return a + b
}

// saturatingMul returns a*factor, clamped to maxDuration when the product would
// overflow. a and factor are non-negative.
func saturatingMul(a time.Duration, factor int64) time.Duration {
	if a <= 0 || factor <= 0 {
		return 0
	}
	if a > maxDuration/time.Duration(factor) {
		return maxDuration
	}
	return a * time.Duration(factor)
}

// deployLimit bounds the deploy and restart phases of one ensureOnce. They are
// slower than preflight by nature (a cold `go build -a` cross-compile, the
// restart stop/health waits), so they get their own budget rather than sharing
// attemptLimit.
func (o Options) deployLimit() time.Duration {
	if o.deployTimeout > 0 {
		return o.deployTimeout
	}
	return 10 * time.Minute
}

func (o Options) waitSleep(ctx context.Context, d time.Duration) error {
	if o.sleep != nil {
		return o.sleep(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// defaultJitter spreads a delay over [d/2, d) so a fleet reconnecting at once
// does not stampede a host.
func defaultJitter(d time.Duration) time.Duration {
	if d <= 1 {
		return d
	}
	half := d / 2
	return half + time.Duration(rand.Int63n(int64(half)))
}

// Manager owns the SSH channels for the configured hosts. It is safe for
// concurrent use.
type Manager struct {
	// ensureDeploy is the deploy pipeline's Ensure-deploy recorder (see
	// SetEnsureDeployHook); nil refuses an Ensure-triggered deploy before any
	// mutating command (§6's durable-record rule). It is published atomically
	// because Ensure reads it on its hot path.
	ensureDeploy atomic.Pointer[EnsureDeployHook]
	// ensureRestart is the restart-only Ensure recorder (see
	// SetEnsureRestartHook); nil refuses a restart-only attempt before any
	// mutating command.
	ensureRestart atomic.Pointer[EnsureRestartHook]
	reg           *hostreg.Registry
	opts          Options
	runner        Runner
	// diagWriter serializes ssh diagnostics from every host onto one sink. Each
	// attach builds its own diagSink over Options.Stderr, and os/exec copies each
	// child's stderr on its own goroutine, so without a shared lock two hosts'
	// copies would write to a caller-supplied writer concurrently — a writer like
	// bytes.Buffer is not safe for that.
	diagWriter *syncio.Writer

	baseCtx context.Context
	cancel  context.CancelFunc

	mu     sync.Mutex
	closed bool
	// closeDone is closed by the first Close once every teardown wait is done. A
	// later concurrent Close blocks on it instead of returning while the first is
	// still closing channels and waiting on ensureWG/supervisorsWG, so "Close
	// returned" means no lifecycle event remains to be delivered for every caller,
	// not just the first.
	closeDone chan struct{}
	closeErr  error
	// supervisors holds, per host, the set of live reconnect loops. A replacement
	// attach registers a new loop without discarding the previous one, and a
	// terminal failure cancels every loop for the host — including one parked in a
	// backoff that a replacement's attach would otherwise have orphaned (a second
	// EventFailed, or an Attached after that Failed, for a host already announced
	// finished).
	supervisors map[string]map[*supervisorLoop]struct{}
	// supervisorsWG counts the live supervise goroutines (each reconnect attempt
	// runs inside one), so Close can wait for them to quiesce before it returns.
	supervisorsWG sync.WaitGroup
	// ensureWG counts in-flight Ensure callers. They are caller goroutines, not
	// supervisors, so Close cannot learn about them from the channel snapshot or
	// supervisorsWG; without this accounting an initial Ensure for a host with no
	// mapped channel would emit its terminal/error events after Close returned.
	ensureWG sync.WaitGroup
	// announced records, per host, the channel whose Attached has no matching
	// Detached yet. Close reads it to pair the events for the channel it tears
	// down without emitting a Detached for one already paired.
	announced map[string]*Channel
	locks     map[string]*hostLockEntry
	chans     map[string]*Channel
	// resolvedTargets records, per host, the executable path this Manager
	// resolved for the host — a deploy target, or a discovered install — so it
	// can be reused when the registry's evener_path is empty. Without it a host
	// whose binary is at the installer default ~/.local/bin/evener (off the
	// non-interactive PATH) was re-deployed on every reconnect, interrupting the
	// host's sessions each time.
	resolvedTargets map[string]string
	// pendingRestarts records, per host, the restart command (a supervisor's
	// restart, or a recorded bootstrap start) recorded before it ran, with the
	// identity of the hub it was meant to replace. A restart that left no
	// listener, or that left the old process serving, leaves this set, and the
	// next Ensure retries it.
	pendingRestarts map[string]pendingRestartState
	ownerWitnesses  map[string]selectedOwner
}

// hubIdentity identifies a running hub from its /api/health body: the version it
// reports, the build's backend_git_sha, and, when the body carries one, its
// process start time. Version alone cannot tell two builds apart when both are
// "dev" — an unstamped controller and an unstamped host — so the start time is
// what proves a restart produced a new process rather than leaving the old one
// serving; on the snapshot channel the version cannot tell two builds apart at
// all, so the git SHA is what a snapshot pin compares.
type hubIdentity struct {
	version   string
	gitSHA    string
	startedAt time.Time
}

// differentProcessFrom reports whether h is PROVABLY a different process from
// other: both start times must be known, and must differ. It is the strict
// counterpart of a plain same-process test for the caller that must decide
// whether a recorded restart actually produced a replacement. An unknown
// identity on either side (a health body without started_at) proves nothing and
// is treated as unresolved: the restart stays pending and is retried, so an old
// hub with the expected version and no start timestamp cannot clear the marker
// and be attached to.
func (h hubIdentity) differentProcessFrom(other hubIdentity) bool {
	return !h.startedAt.IsZero() && !other.startedAt.IsZero() && !h.startedAt.Equal(other.startedAt)
}

// pendingRestartState retains a deployment or restart before its first remote
// write, together with the requested build and the process it must replace.
// A deployment may not yet have resolved its restart command.
type pendingRestartState struct {
	command  string
	selected *selectedOwner
	// relaunchTarget pins the executable destination across an ad-hoc drain
	// and subsequent stopped retries, separately from a deployment write target.
	relaunchTarget string
	// nextEnv is the validated replacement environment, separate from the live
	// predecessor's selected.env. Nil retains legacy predecessor-env semantics.
	nextEnv         []string
	replaced        hubIdentity
	expectedVersion string
	expectedGitSHA  string
	binding         *effectBinding
	// deployment retains a write whose installed build has not yet been
	// reconciled, including the interval before a restart command is known.
	deployment        bool
	writeAcknowledged bool
	// installTarget is the canonical destination recorded before the write,
	// distinct from selected.host.EvenerPath, which may be a launch symlink.
	installTarget string
	restart       bool
	// inPlaceDispatched records that the remote hub's own restart RPC was
	// dispatched for this intent. Until verification settles it, ensureOnce may
	// attach to the restarted hub without running a second SSH restart leg.
	inPlaceDispatched bool
	// skipOwnerProbe records that this deployment intentionally skipped SSH
	// owner-process scraping because the serving hub's launch path matched the
	// install target, so later repair uses the recorded target directly.
	skipOwnerProbe bool
	// start records that this command STARTS a hub where none was serving (the
	// bootstrap path, which refuses to run while a listener holds the address)
	// rather than replacing a process. A recovered start has no predecessor to
	// exclude, so its health verification accepts the expected version alone; a
	// recovered replacement must still prove it replaced the process it recorded.
	start bool
}

// New builds a Manager over reg's validated hosts. opts.Runner defaults to the
// production execRunner, so a test must inject a fake to stay off ssh.
func New(reg *hostreg.Registry, opts Options) *Manager {
	baseCtx, cancel := context.WithCancel(context.Background())
	return &Manager{
		reg:             reg,
		opts:            opts,
		runner:          opts.runner(),
		diagWriter:      syncio.NewWriter(opts.stderr()),
		baseCtx:         baseCtx,
		cancel:          cancel,
		closeDone:       make(chan struct{}),
		locks:           map[string]*hostLockEntry{},
		chans:           map[string]*Channel{},
		resolvedTargets: map[string]string{},
		pendingRestarts: map[string]pendingRestartState{},
		supervisors:     map[string]map[*supervisorLoop]struct{}{},
		announced:       map[string]*Channel{},
	}
}

// Registry returns the registry this manager dials and mutates through: the
// same instance Ensure validates against and AddHost and RemoveHost commit to.
// The hub's host surfaces share it — hostRegistryFromConfig prefers it when a
// caller threads the manager without a separate RemoteHostRegistry — so a
// runtime Add is visible to every reader and an added host is Ensure-able,
// instead of the surfaces splitting between the manager's registry and a
// fresh copy built from the configured entries.
func (m *Manager) Registry() *hostreg.Registry { return m.reg }

// attachHandoff builds the caller's post-verification handoff for ch: under the
// caller's still-held gate it starts the supervisor that owns the channel. The
// start dedupes under the manager mutex — a channel a loop already owns is left
// to it — so two handoffs using the same held operation cannot register
// duplicate loops for one channel, and the handoff reports true when the
// channel is supervised, started or already owned. It refuses when the gate is
// no longer held by holder — a released or re-registered hold must not start a
// supervisor under another holder's exclusion — and it is safe to call more
// than once: the first call's result is reported for every repeat.
func (m *Manager) attachHandoff(host hostreg.Host, ch *Channel, holder hostops.Holder) func() bool {
	var once sync.Once
	result := false
	return func() bool {
		once.Do(func() {
			entry := m.hostGateEntryFor(host.Name, holder)
			if entry == nil {
				return
			}
			// The decision and the registration are one critical section inside
			// startSupervise: an already-supervised channel is left to its loop
			// and reported supervised, never raced by a second loop.
			result = m.startSupervise(host, ch, entry)
		})
		return result
	}
}

// ClientIfAttached returns name's current initialized client ONLY while a live,
// not-closed channel is installed, and reports false otherwise. It is the
// non-dialing lookup a background caller (component 06's fleet snapshot) and the
// notification broker's reconnect rebind (component 05) use in place of Ensure:
// it never spawns ssh, preflights, deploys, or attaches, so it can neither
// eagerly attach a dormant host nor re-dial one that dropped between a check and
// the call.
//
// Liveness is decided by the same predicate Ensure and Attached use
// (liveChannel: present, not closed, not lost), read together with the manager's
// open state so a client is never offered once shutdown has begun: the rebind
// runs from a lifecycle callback, including Close's own Detached, and a channel
// Close is tearing down must not be handed out. It deliberately does NOT take the
// per-host gate:
// EventAttached is delivered under that lock (see Options.OnEvent) and the
// rebind that consumes this lookup runs from that callback, so a re-entrant
// acquisition would deadlock. The installed channel is read under the manager
// mutex, which is the lock that publishes and clears it.
func (m *Manager) ClientIfAttached(name string) (*appwire.Client, bool) {
	// An unknown host is not attached by definition; attachedChannel reports it
	// as such instead of inventing the ErrHostNotFound Ensure would.
	ch, ok := m.attachedChannel(name)
	if !ok {
		return nil, false
	}
	return ch.Client(), true
}

// installedLiveChannel returns name's channel only while the manager is still
// open and the channel is usable, reading m.closed and the map under one mutex
// acquisition so the two can never be observed apart. ClientIfAttached is the
// rebind path a lifecycle callback uses, and Close emits its Detached while the
// channel is still mapped and not yet closed: a check that is not atomic with the
// lookup lets that callback rebind to a channel Close is tearing down.
func (m *Manager) installedLiveChannel(name string) (*Channel, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, false
	}
	ch := m.chans[name]
	if ch == nil || ch.isClosed() || ch.isLost() {
		return nil, false
	}
	return ch, true
}

// ChannelIfAttached returns name's installed live channel ONLY while a live,
// not-closed channel is installed, and reports false otherwise. It is the
// atomic primitive behind the attached-only accessors, and the one production
// wiring actually uses: cmd/evener-hub/main.go backs both
// hubcore.WebConfig.RemoteHostFacts (remoteHostFactsForChannel) and
// RemoteHostHandshake (remoteHostHandshakeForChannel) with one
// ChannelIfAttached lookup each, rather than with PreflightIfAttached. The
// generation guard lives at that call site —
// `ch.Client() == client` — so a caller that must not mix two connection
// generations reads the channel's client, preflight, and handshake from the
// single value this returns and refuses when its client differs, so a
// supervisor reconnect between two separate lookups cannot splice one
// generation's facts onto another's client. Like ClientIfAttached it takes the
// manager-wide mutex, not the per-host gate, and never spawns ssh, preflights,
// deploys, or attaches.
func (m *Manager) ChannelIfAttached(name string) (*Channel, bool) {
	return m.attachedChannel(name)
}

// PreflightIfAttached returns name's captured preflight facts ONLY while a
// live, not-closed channel is installed, and reports false otherwise. It is
// NOT the production backing for hubcore.WebConfig.RemoteHostFacts: that seam
// is remoteHostFactsForChannel, built on ChannelIfAttached with the channel
// generation guard (`ch.Client() == client`) at the call site. This accessor
// has no non-test caller; it is retained for tests and as a convenience for a
// caller that does not need the generation guard. Like ClientIfAttached it
// takes the manager-wide mutex, not the per-host gate, and never spawns ssh,
// preflights, deploys, or attaches.
func (m *Manager) PreflightIfAttached(name string) (Preflight, bool) {
	ch, ok := m.attachedChannel(name)
	if !ok {
		return Preflight{}, false
	}
	return ch.Preflight(), true
}

// attachedChannel resolves name to its installed live channel, normalizing the
// name through the registry exactly as ClientIfAttached does. It is the shared
// body of the attached-only lookups so their liveness predicate cannot drift.
func (m *Manager) attachedChannel(name string) (*Channel, bool) {
	if m.reg == nil {
		return nil, false
	}
	host, ok := m.reg.Get(name)
	if !ok {
		return nil, false
	}
	return m.installedLiveChannel(host.Name)
}

// lostAfterPublish retires the channel Ensure just published when the link died
// between the publish and the caller taking it, and classifies the outcome. It
// runs with name's host lock held, before the caller closes the published
// channel.
//
// publishChannel has already taken the map slot from stale, whose supervisor is
// blocked on this lock: clearing the map without giving the slot back would leave
// that supervisor owning nothing and orphan the host until the next Ensure, so
// the slot returns to stale exactly as the pre-publish check preserves it. When
// Close landed between the checks that guard this path, the manager — not the
// host — ended the attempt: the drop is then terminal, and reporting the
// retryable one would send the caller around a loop that cannot succeed.
//
// Close owns the events for the channels it tears down, but its snapshot holds
// the replacement this call already published (or nothing) and never stale, so it
// cannot pair stale's outstanding Attached: the Detached is emitted here, exactly
// as the sibling pre-announce path at the isClosed/isClosed check does.
func (m *Manager) lostAfterPublish(name string, stale *Channel) error {
	var generation uint64
	if cur := m.clearChannel(name); cur != nil {
		generation = cur.host.Generation
	}
	if stale != nil {
		if !m.restoreChannel(name, stale) {
			// Close won the race between the pre-publish check and here: its
			// snapshot sees the replacement, so stale's Attached would otherwise
			// leak. Pair it now that the manager is terminal.
			m.detachEvent(name, StateDisconnected)
			return ErrManagerClosed
		}
	} else if m.isClosed() {
		return ErrManagerClosed
	} else {
		m.stateAfterFailedAttach(name, generation, errChannelDropped(name))
	}
	return errChannelDropped(name)
}

// channelUsable classifies a channel's fitness to hand to a caller: nil when it
// is usable, ErrManagerClosed when the manager itself has closed (terminal), and
// a retryable error when the link died under us. A lost channel is not a closed
// manager: conflating the two reported a recoverable link drop as terminal.
func (m *Manager) channelUsable(name string, ch *Channel) error {
	if m.isClosed() {
		return ErrManagerClosed
	}
	if ch.isClosed() || ch.isLost() {
		return errChannelDropped(name)
	}
	return nil
}

// errChannelDropped reports a channel that died before it could be used. It is
// deliberately not ErrManagerClosed: the manager is healthy and the channel's
// supervisor is already reconnecting, so the caller should retry rather than
// treat the host as finished.
func errChannelDropped(name string) error {
	return fmt.Errorf("%w: host %q link dropped before the channel was usable", ErrSSHStart, name)
}

// Close cancels every supervisor and closes every live channel. It is terminal
// for the Manager: the base context stays canceled, and a later Ensure reports
// ErrManagerClosed rather than attaching a channel nothing would supervise.
//
// Concurrent callers all wait for the same teardown. A second Close blocks until
// the first has finished closing channels and joining ensureWG/supervisorsWG, so
// each caller can treat its own return as the point after which no lifecycle
// event will be delivered; every caller receives the same teardown error.
func (m *Manager) Close() error {
	m.mu.Lock()
	if m.closed {
		done := m.closeDone
		m.mu.Unlock()
		<-done
		return m.closeErr
	}
	m.closed = true
	m.cancel()
	type entry struct {
		name string
		ch   *Channel
	}
	chans := make([]entry, 0, len(m.chans))
	for name, ch := range m.chans {
		chans = append(chans, entry{name: name, ch: ch})
	}
	m.mu.Unlock()

	var first error
	for _, e := range chans {
		// Serialize with Ensure and this host's supervisor: both hold the host
		// lock while they inspect or publish its channel, so a channel cannot be
		// announced as usable after its teardown has begun.
		lock := m.hostLock(e.name)
		lock.Lock()
		lock.holdAs(hostops.Holder{Kind: hostops.HolderManager, Activity: "close"})
		// Pair the Attached a consumer saw with a Detached, under the same lock
		// that ordered them: the supervisor returns on the canceled base context
		// without emitting one, so shutdown is where that channel's source is
		// dropped. claimAnnounced makes this a no-op for a channel whose Detached
		// was already emitted (a replacement retired as Close raced it).
		if m.claimAnnounced(e.name, e.ch) {
			m.detachEvent(e.name, StateDisconnected)
		}
		err := e.ch.Close()
		// No channel may remain mapped once Close returns: a consumer that treats
		// Close as terminal must not find an entry that looks live afterwards.
		m.clearChannel(e.name)
		lock.Unlock()
		m.releaseHostLock(e.name)
		if err != nil && first == nil {
			first = err
		}
	}
	// Wait out any in-flight Ensure caller. An initial Ensure for a host with no
	// mapped channel is a caller goroutine, not a supervisor: it is absent from the
	// channel snapshot and from supervisorsWG, so only this accounting keeps its
	// terminal/error emissions from surfacing after Close returns.
	m.ensureWG.Wait()
	// Wait for the supervisors to quiesce. baseCtx is already canceled, so each
	// one ends after at most one state transition; letting Close return first
	// would surface lifecycle events after Close, which consumers treat as
	// terminal. OnEvent runs synchronously, so any event a supervisor still emits
	// is delivered before this returns.
	m.supervisorsWG.Wait()
	// No recovery producer remains. Release validators captured by unfinished
	// effects, including hosts without a mapped channel at shutdown.
	m.mu.Lock()
	clear(m.pendingRestarts)
	m.mu.Unlock()
	// Publish the outcome and release every concurrent caller at once. The write
	// happens-before the close, and each waiter's receive happens-after it, so the
	// closeErr a waiter reads is ordered without the mutex.
	m.closeErr = first
	close(m.closeDone)
	return first
}

// teardownHostChannel performs the channel half of a host teardown while the
// caller holds the host lock: it stops the supervisor — a loop parked in
// backoff would otherwise re-attach behind the teardown and a removed host
// would come back on its own — then drops the mapped channel together with
// the per-host caches, so a detached host's caches do not survive the detach
// and a re-add starts clean rather than inheriting this identity's deploy
// marker, resolved executable, or pending restart. claimAnnounced pairs the
// Attached a consumer saw with a Detached under the same lock that ordered
// them, and makes the pairing a no-op for a channel whose Detached was
// already emitted — so a Close racing the teardown cannot pair it twice. The
// returned channel is the one that was mapped, for the caller to reap at the
// position its own discipline fixes: the self-acquiring entries (RemoveHost
// and UpdateHost) reap after releasing the host lock, while the under-gate
// entries reap inside the caller's own reservation, which the caller releases
// last (registry spec 08 §4's "gate released last"; the AttachUnderGate
// precedent reaps the same way). The lock spans the map mutation so no Ensure
// can interleave between the clear and the reap; Channel.Close's wait on the
// ssh child's exit needs no lock either way. Callers hold the host lock.
//
// captured is the identity the caller resolved before the gate, and
// hadCaptured says whether it resolved one at all. It scopes the teardown to
// that identity: a remove/re-add that swapped the name's entry while the
// caller waited for the gate leaves the re-added host's own attach mapped
// under the name, and a channel built from a strictly newer registration is
// that host's live channel — with its supervisor and its caches — which
// nothing here was asked to touch. The caller's own identity still comes
// down, and a name with no captured identity keeps the sweep of an older
// attach's channel.
// The teardown is scoped to the identity the caller captured. A name whose
// channel or reconnect loop belongs to a strictly newer registration is the
// re-added host's own live state: reaping that channel, cancelling the loop
// reconnecting it, or clearing the caches it is using would leave a host whose
// add answered success silently offline. The captured identity's own resources
// still come down, and a name with no captured identity keeps the sweep of an
// older attach's channel.
func (m *Manager) teardownHostChannel(name string, captured hostreg.Host, hadCaptured bool) *Channel {
	newer := func(generation uint64) bool { return hadCaptured && generation > captured.Generation }
	// The loops first: one reconnecting a newer registration is that host's own
	// live state, and cancelling it would leave nobody to bring the host back.
	stoppedAny, reconnectingNewer := m.stopSupervisorsBefore(name, newer)
	m.mu.Lock()
	ch := m.chans[name]
	if ch != nil && newer(ch.host.Generation) {
		// The re-added host's own live channel: it stays mapped, and its
		// Attached stays unpaired.
		m.mu.Unlock()
		return nil
	}
	delete(m.chans, name)
	m.mu.Unlock()
	if !reconnectingNewer {
		m.clearHostCaches(name)
	}
	if ch != nil && m.claimAnnounced(name, ch) {
		m.detachEvent(name, StateDisconnected)
	}
	// A startup reconnect between attempts has no channel to pair, but it was
	// the host's only recovery owner: after its teardown the host is
	// disconnected, unless a newer registration's loop still owns recovery.
	if ch == nil && stoppedAny && !reconnectingNewer {
		m.stateEvent(name, StateDisconnected)
	}
	return ch
}

// stopSupervisorsBefore ends every reconnect loop name still has except the
// loops reconnecting a registration newer than the caller captured. It reports
// whether at least one loop was stopped (stoppedAny) and whether any newer
// registration's loop remains running (keptAny). Ending all of the others, not
// just the most recent, is what reaches a predecessor parked in backoff after a
// replacement attach registered over it; skipping the newer ones is what keeps
// a stale teardown from cancelling the re-added host's own reconnect.
func (m *Manager) stopSupervisorsBefore(name string, newer func(uint64) bool) (stoppedAny, keptAny bool) {
	m.mu.Lock()
	loops := m.supervisors[name]
	if len(loops) == 0 {
		m.mu.Unlock()
		return false, false
	}
	kept := make(map[*supervisorLoop]struct{}, len(loops))
	var ended []*supervisorLoop
	for loop := range loops {
		if newer(loop.host.Generation) {
			kept[loop] = struct{}{}
			continue
		}
		ended = append(ended, loop)
	}
	if len(kept) == 0 {
		delete(m.supervisors, name)
	} else {
		m.supervisors[name] = kept
	}
	m.mu.Unlock()
	for _, loop := range ended {
		loop.cancel()
	}
	return len(ended) > 0, len(kept) > 0
}

// RemoveHost deregisters name and tears down its channel as one atomic step:
// under the host lock it drops the registry entry, stops the supervisor, and
// clears the mapped channel together with the per-host caches, so a concurrent
// Ensure cannot publish a fresh channel for a host that is deregistered — its
// registry recheck under the same lock sees the entry gone and refuses.
// Dropping the registry entry and channel under one lock prevents a racing
// Ensure from dialing and publishing between the two. The registry is the
// manager's own (New takes it), so this method owns the whole lifecycle the
// hub's host manager drives: persist first at the caller, then RemoveHost once,
// and nothing is resurrected.
//
// This never dials, an unknown name is a no-op returning nil, and a second
// call for the same name is a no-op. Both the Detached pairing and channel
// unmap run through teardownHostChannel under the lock, and the unmapped
// channel is reaped after the lock is released. A nil registry is an error
// rather than a silent no-op:
// a removal that committed nothing must not report success — a Remove that
// answered Removed:true while the host stayed in the live registry would
// leave it listed as removable-but-never-removed, mislabeled and unremovable
// — mirroring AddHost's loud-refusal posture.
//
// The removal targets the identity the call resolved before the gate, not
// whatever holds the name when the gate is taken: a remove/re-add that swaps
// the entry while this call waits leaves the re-added host — its registry
// entry and its own channel — untouched.
func (m *Manager) RemoveHost(name string) error {
	if m.reg == nil {
		return errors.New("sshconn: RemoveHost with no registry")
	}
	// Trimmed for the lock key exactly as AddHost trims and as the registry's
	// Get and Remove trim what they are given: a padded spelling must take the
	// same host gate as its canonical name rather than mint a second gate for
	// one host that a concurrent teardown of the canonical name races.
	name = strings.TrimSpace(name)
	host, ok := m.reg.Get(name)
	if ok {
		// The registry is the authority on the name's spelling, and every map
		// below is keyed off host.Name, exactly as Ensure does.
		name = host.Name
	}
	lock := m.hostLock(name)
	defer m.releaseHostLock(name)
	lock.Lock()
	lock.holdAs(hostops.Holder{Kind: hostops.HolderManager, Activity: "remove"})
	ch, err := m.removeHostUnderLock(name, host, ok)
	lock.Unlock()
	if err != nil {
		return err
	}
	// The reap runs after the lock is released: Channel.Close blocks on the
	// ssh child's exit, and nothing references the channel once the map entry
	// is gone.
	if ch != nil {
		_ = ch.Close()
	}
	return nil
}

// removeHostUnderLock is RemoveHost's registry-and-channel teardown body with
// no lock operation of its own: the caller holds the host gate (RemoveHost by
// acquiring it, RemoveHostUnderGate under the caller's own reservation) and
// calls this inside that hold. It returns the channel the teardown unmapped,
// for the caller to reap at the position its own discipline fixes.
func (m *Manager) removeHostUnderLock(name string, host hostreg.Host, hadHost bool) (*Channel, error) {
	// Under the gate the name can hold a registration this call never captured
	// — an add that landed the name while this call waited, the mirror of the
	// remove/re-add below — so the unknown-name half is re-checked here rather
	// than trusted from the lookup above: a host whose add is about to answer
	// success is not this call's to remove, and sweeping its channel would kill
	// the attach that add's caller is about to use. A name that still holds
	// nothing keeps the no-op the doc promises. (Under an under-gate caller
	// there is no wait to cover, and the re-check is the same no-op.)
	if !hadHost {
		if _, exists := m.reg.Get(name); exists {
			return nil, nil
		}
	}
	// A remove/re-add can swap the name's entry in the window this call spent
	// waiting for the gate, which leaves a different registration here. The
	// identity this call was asked to remove is gone by then — the swap's own
	// removal tore it down — so its registry entry is not this call's to drop:
	// taking the replacement's would deregister the host its caller re-added,
	// behind that add's own success. The channel half below still runs, scoped
	// by the captured identity.
	if !hadHost || m.reg.SameRegistration(name, host) {
		// Registry entry first, under the same lock the rechecks in Ensure and
		// reconnectOnce consult: once it is gone no attach path can publish. An
		// unknown name is the no-op the doc promises — the entry is already gone,
		// but a channel an older attach published for it still comes down.
		if err := m.reg.Remove(name); err != nil && !errors.Is(err, hostreg.ErrUnknownHost) {
			return nil, err
		}
	}
	return m.teardownHostChannel(name, host, hadHost), nil
}

// RemoveHostUnderGate runs RemoveHost's teardown under the caller's
// already-held per-host gate: §4's "gate released last" for a removal (registry
// spec 08 §4; deploy pipeline 08b §5's mutation rebind ordering, "the gate
// releases last. No gate waiter can acquire a half-rebound host"). The caller —
// the hub's `remove` mutation — reserves the gate before its staged commit and
// keeps it through the commit and this teardown, presenting the holder its
// reservation registered (hostGateEntryFor's exact comparison). This method
// never acquires the gate: it is the same non-reentrant per-host lock, so
// re-acquiring it would deadlock, and re-acquiring after an early release would
// be a second exclusion with a gap the caller's reservation is supposed to
// close. A free gate, or one held by a different holder, refuses with
// hostops.ErrGateNotHeld before anything live moves.
//
// Everything this call does runs inside the caller's hold — the registry drop,
// the supervisor stop, the channel unmap, and the reap of the unmapped channel
// — because the caller releases the reservation last (08 §4: "commit first,
// then rebind/teardown, gate released last"). Reaping under the hold is safe:
// Channel.Close waits on the ssh child's exit, which needs no lock, exactly as
// AttachUnderGate reaps a restart's dropped predecessor under its caller's
// hold.
//
// The removal targets the identity resolved under the caller's hold, not
// whatever holds the name later: this call's span cannot overlap another
// remove/re-add of the name, because the name's gate is held throughout.
func (m *Manager) RemoveHostUnderGate(name string, holder hostops.Holder) error {
	if m.reg == nil {
		return errors.New("sshconn: RemoveHostUnderGate with no registry")
	}
	// Trimmed for the gate key exactly as TryAcquire trims the acquisition the
	// caller made, so a padded spelling still presents its own hold.
	name = strings.TrimSpace(name)
	if !m.hostGateHeldBy(name, holder) {
		return fmt.Errorf("%w: host %q; RemoveHostUnderGate runs under the caller's hold and never acquires the gate", hostops.ErrGateNotHeld, name)
	}
	host, ok := m.reg.Get(name)
	if ok {
		// The registry is the authority on the name's spelling, exactly as in
		// RemoveHost.
		name = host.Name
	}
	ch, err := m.removeHostUnderLock(name, host, ok)
	if ch != nil {
		_ = ch.Close()
	}
	return err
}

// AddHost registers entry in the manager's own registry under the same
// per-host gate RemoveHost and the attach paths coordinate on. The hub's host
// manager routes its re-adds through here so a remove/re-add of a name can
// never interleave with an attach for it: once an Ensure holds the gate, the
// entry it captured cannot be swapped before its pre-publish recheck, and a
// parked Ensure that takes the gate after the swap sees the new identity at
// its recheck and refuses the stale attach instead of publishing it.
//
// Validation and normalization are the registry's own (Registry.Add), so this
// inserts exactly what hostreg would; only the locking discipline is added. A
// nil registry is an error rather than a silent no-op — an add that committed
// nothing must not report success. The gate acquisition is try-acquire and
// answers the typed busy error when the name's gate is held (see the note at
// the acquisition): the hub's Add calls this inside the mutation mutex, and
// nothing may wait on a gate while holding that mutex.
func (m *Manager) AddHost(entry hostreg.Host) error {
	if m.reg == nil {
		return errors.New("sshconn: AddHost with no registry")
	}
	// Trimmed for the lock key exactly as Get and Remove trim what they are
	// given, so a padded spelling takes the same gate as its canonical name —
	// and held in a name so the release below pairs this exact acquisition.
	name := strings.TrimSpace(entry.Name)
	lock := m.hostLock(name)
	defer m.releaseHostLock(name)
	// Try-acquire, never wait (deploy pipeline 08b §5's acquisition rule): the
	// hub's Add calls this while holding the process-wide mutation mutex, and
	// the pipeline takes the gate *before* that mutex — so a blocking
	// acquisition here would be the one reverse-order wait that can close a
	// deadlock cycle with a plan. A held gate is the typed busy refusal instead.
	if !lock.TryLock() {
		return hostops.Busy(name, lock.holderOf())
	}
	lock.holdAs(hostops.Holder{Kind: hostops.HolderManager, Activity: "add"})
	defer lock.Unlock()
	return m.reg.Add(entry)
}

// UpdateHost replaces name's registry entry with entry and tears the host's
// channel down as one atomic step, under the per-host gate. Inside the one
// hold the order is fixed: refuse an absent name, validate, then tear the
// retired channel down, then swap the registry, then release.
//
// The teardown comes BEFORE the swap because a gate-free reader must never pair
// the new entry with the retired channel. The row build behind host/list and
// host/status takes no host gate: it snapshots the registry and then resolves
// the channel by name alone (ClientIfAttached/ChannelIfAttached compare no
// registrations). If the swap landed first, such a reader could take the new
// entry inside that window and pair it with the still-mapped channel of the
// identity this call is retiring, record the retired host's handshake and facts
// under the new generation — which is above the generation fence the swap
// itself advances — and render the retired host's server facts for the new
// identity until the next successful attach. Unmapping the channel before the
// new generation becomes visible makes that pairing impossible. The reverse
// window, the old entry observed with no channel, is harmless: it can only make
// a row render offline, and the retire leaves that clean.
//
// An absent name is refused and the entry validated before the teardown because
// the caller's contract is that an error from this method means nothing live
// changed. The absence check runs first: Registry.Update is the authority on
// ErrUnknownHost and rechecks it under its own lock, but by the time it runs
// below the channel is already retired, so a name a directly driven registry
// dropped would otherwise be disconnected while still live. hostreg.ValidateEntry
// is the side-effect-free half of the same Normalize+validateEntry pass
// Registry.Update runs, so checking it here lets the teardown stay
// unconditional — a shape refusal returns before the channel is touched, and
// the swap below cannot refuse for a shape reason. Only a directly driven
// registry can still refuse the swap (the name dropped inside the gate hold
// after the capture); that path returns the error with the retired channel
// already gone, and the host reattaches on the next Ensure.
//
// Every update tears the channel down, whether or not the edit changed a field
// the dial reads. The reason is the fence, not the dial: a supervisor captures
// the entry it supervises when it starts, and reconnectOnce refuses to publish a
// replacement once SameRegistration no longer matches that capture — so a
// channel kept across an update that advanced the generation could never be
// reconnected by the supervisor that owns it, and the host would go dark on the
// next link drop with nothing to bring it back. Retiring the channel with the
// identity keeps one rule instead of a rebind path.
//
// It never dials, deploys, or attaches. An unknown name is hostreg's own
// ErrUnknownHost, and a nil registry is an error rather than a silent no-op,
// mirroring AddHost and RemoveHost: an update that committed nothing must not
// report success.
//
// onRetire, when non-nil, runs while the per-host gate is still held, in the
// same hold as the swap: after the registry already holds the new entry and the
// retired identity's teardown (its Detached included) has been emitted, and
// immediately before the gate is released. That placement is the contract, not
// an implementation detail. Every lifecycle event is delivered synchronously
// with the gate held, so a concurrent attach can only start for the new
// generation once the gate is free; a caller's per-identity state retired from
// this hook therefore cannot have a new-generation event interleave between the
// swap and the retirement and be erased by it. The hook runs only on a swap
// this call actually made: never on a refusal, and the pre-swap capture it is
// handed is guaranteed present, because an absent name is refused before
// anything live moves.
//
// The hook receives the entry the swap actually retired — the pre-swap capture,
// its Generation included — so a caller can retire per-identity state by
// generation rather than by timing: it can mark every row built from that
// identity (or any earlier one) as retired, which is what makes the retirement
// immune to a late write from a row that captured the old entry before the
// swap but only reaches its state write after the hook. The hook must not call
// back into Manager — the gate is non-reentrant — and must not take a lock
// another goroutine may hold while parked on this gate.
func (m *Manager) UpdateHost(entry hostreg.Host, onRetire func(retired hostreg.Host)) error {
	if m.reg == nil {
		return errors.New("sshconn: UpdateHost with no registry")
	}
	// Trimmed for the lock key exactly as AddHost trims, so a padded spelling
	// takes the same host gate as its canonical name.
	name := strings.TrimSpace(entry.Name)
	lock := m.hostLock(name)
	defer m.releaseHostLock(name)
	lock.Lock()
	lock.holdAs(hostops.Holder{Kind: hostops.HolderManager, Activity: "update"})
	ch, err := m.updateHostUnderLock(entry, onRetire)
	lock.Unlock()
	// The reap runs after the lock is released, exactly as RemoveHost's does:
	// Channel.Close blocks on the ssh child's exit.
	if ch != nil {
		_ = ch.Close()
	}
	return err
}

// updateHostUnderLock is UpdateHost's rebind body with no lock operation of its
// own: the caller holds the host gate (UpdateHost by acquiring it,
// UpdateHostUnderGate under the caller's own reservation) and calls this inside
// that hold. It returns the channel the rebind unmapped — on the registry
// refusal too, since the teardown has already run by then — for the caller to
// reap at the position its own discipline fixes.
func (m *Manager) updateHostUnderLock(entry hostreg.Host, onRetire func(retired hostreg.Host)) (*Channel, error) {
	name := strings.TrimSpace(entry.Name)
	// The identity this call retires is resolved under the gate, and so is the
	// swap: a remove/re-add that took the name while this call waited is not
	// this call's to tear down, and the teardown below is scoped to the entry
	// the update actually replaced. The capture is guaranteed present on every
	// path that reaches the teardown — an absent name is refused immediately
	// below — so hadCaptured reads as "there is an identity here to retire" for
	// teardownHostChannel's own contract.
	before, hadCaptured := m.reg.Get(name)
	// Refuse an absent name before anything live moves, in the same gate hold as
	// the swap it guards. Registry.Update is the authority on this refusal and
	// rechecks it under its own lock, but by the time it runs below the teardown
	// has already retired the channel: an update whose name a directly driven
	// registry dropped (one bypassing this manager) would disconnect a host that
	// is still live and then answer an error — exactly the "an error means
	// nothing live changed" contract the validate-first step exists to keep.
	// The message is Registry.Update's own — fmt.Errorf("%w: %q",
	// ErrUnknownHost, name) — so callers' errors.Is keeps working across the
	// moved check.
	if !hadCaptured {
		return nil, fmt.Errorf("%w: %q", hostreg.ErrUnknownHost, name)
	}
	// Validate before anything live moves. The caller's contract is that an
	// error from this method means nothing live changed, so a refused update
	// must not have torn the host's channel down on its way out. ValidateEntry
	// is the side-effect-free half of the same Normalize+validateEntry pass
	// Registry.Update runs below; doing it here, ahead of the teardown, is what
	// lets the teardown stay unconditional — the swap below can then refuse only
	// for a reason independent of the entry's shape.
	if err := hostreg.ValidateEntry(entry); err != nil {
		return nil, err
	}
	// The teardown targets the captured entry's own spelling. The capture is
	// guaranteed present — an absent name was refused above — so before.Name is
	// always a real host and there is no fallback to the gate key: a fallback
	// keyed to name could never run, and the empty name it once guarded against
	// (a directly driven registry inserting the name inside the capture/swap
	// window) is now refused before the teardown instead of swapped past it.
	// Tear the retired channel down BEFORE the swap becomes visible. A gate-free
	// row build resolves a name through the registry and then looks the channel
	// up by name alone, so a swap that landed first would let it pair the new
	// entry with this retired channel; unmapping first closes that window. See
	// the method comment.
	ch := m.teardownHostChannel(before.Name, before, hadCaptured)
	if m.opts.beforeUpdateHostSwap != nil {
		m.opts.beforeUpdateHostSwap(name)
	}
	if err := m.reg.Update(entry); err != nil {
		// Validation above already passed, so this refusal is not a shape
		// refusal: only a directly driven registry — one whose name was dropped
		// from under the gate — can reach it. The entry is unchanged and the
		// retired channel is already gone; the host reattaches on the next
		// Ensure, which finds no channel under the name and dials fresh. Reap
		// the channel this call did retire — the close blocks on the ssh child's
		// exit, so it happens at the caller's reap position, as everywhere else
		// — and report the refusal.
		return ch, err
	}
	// The caller's retirement runs under the gate, in the same hold as the swap,
	// so no new-identity lifecycle event can interleave before it: an attach
	// cannot acquire the gate until it is released below. It receives the entry
	// the swap replaced — the capture above, guaranteed present because an
	// absent name was refused before the teardown — so the caller retires by
	// identity rather than by timing.
	if onRetire != nil {
		onRetire(before)
	}
	// The post-swap seam runs last in the hold, so the window it exposes is
	// exactly "the swap and the caller's retirement are done, the gate is still
	// ours": a directly driven registry change made here lands after the committed
	// swap and the retirement, inside the same gate hold, and before any gate-free
	// reread the caller makes. It runs only down this path — a refusal returned
	// above — so a test can key it to a swap that actually happened.
	if m.opts.AfterUpdateHostSwap != nil {
		m.opts.AfterUpdateHostSwap(name)
	}
	return ch, nil
}

// UpdateHostUnderGate runs UpdateHost's rebind under the caller's already-held
// per-host gate: §4's "gate released last" for an edit (registry spec 08 §4;
// deploy pipeline 08b §5's mutation rebind ordering, "the gate releases last.
// No gate waiter can acquire a half-rebound host"). The caller — the hub's
// `update` mutation — reserves the gate before its staged commit and keeps it
// through the commit and this rebind, presenting the holder its reservation
// registered (hostGateEntryFor's exact comparison). This method never acquires
// the gate: it is the same non-reentrant per-host lock, so re-acquiring it
// would deadlock, and re-acquiring after an early release would be a second
// exclusion with a gap the caller's reservation is supposed to close. A free
// gate, or one held by a different holder, refuses with hostops.ErrGateNotHeld
// before anything live moves.
//
// Everything this call does runs inside the caller's hold — the retired
// channel's teardown, the registry swap, the caller's retirement hook, and the
// reap of the unmapped channel — because the caller releases the reservation
// last (08 §4: "commit first, then rebind/teardown, gate released last").
// Reaping under the hold is safe: Channel.Close waits on the ssh child's exit,
// which needs no lock, exactly as AttachUnderGate reaps a restart's dropped
// predecessor under its caller's hold.
func (m *Manager) UpdateHostUnderGate(entry hostreg.Host, holder hostops.Holder, onRetire func(retired hostreg.Host)) error {
	if m.reg == nil {
		return errors.New("sshconn: UpdateHostUnderGate with no registry")
	}
	// Trimmed for the gate key exactly as TryAcquire trims the acquisition the
	// caller made, so a padded spelling still presents its own hold.
	name := strings.TrimSpace(entry.Name)
	if !m.hostGateHeldBy(name, holder) {
		return fmt.Errorf("%w: host %q; UpdateHostUnderGate runs under the caller's hold and never acquires the gate", hostops.ErrGateNotHeld, name)
	}
	ch, err := m.updateHostUnderLock(entry, onRetire)
	if ch != nil {
		_ = ch.Close()
	}
	return err
}

// clearHostCaches drops every per-host record that must not survive a detach or
// removal: the resolved executable path and any pending deployment or restart.
// A re-added host starts clean instead of inheriting
// the previous identity's dial and deploy decisions.
func (m *Manager) clearHostCaches(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.resolvedTargets, name)
	delete(m.pendingRestarts, name)
	delete(m.ownerWitnesses, name)
}

func (m *Manager) currentChannel(name string) *Channel {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.chans[name]
}

// liveChannel returns name's channel when it is present and still usable. A
// channel whose link has dropped is not usable: Ensure must attach a fresh one
// rather than hand back a handle that fails on first use.
func (m *Manager) liveChannel(name string) *Channel {
	m.mu.Lock()
	defer m.mu.Unlock()
	ch := m.chans[name]
	if ch == nil || ch.isClosed() || ch.isLost() {
		return nil
	}
	return ch
}

// Attached reports whether host currently has a usable channel: one that has
// been established, has not been closed, and has not lost its link. A host that
// has never been Ensure'd is not attached; the hub's background refresh
// attaches lazily, so this converges within one refresh interval. A link-lost
// channel reports detached as soon as markLost closes lost, before the
// supervisor wakes to clear and replace it.
func (m *Manager) Attached(name string) bool {
	ch := m.currentChannel(name)
	return ch != nil && !ch.isClosed() && !ch.isLost()
}

// publishChannel records ch as name's channel unless Close already ran, in which
// case nothing would ever supervise it: the caller reaps ch and reports
// ErrManagerClosed instead.
//
// registration is the entry the channel was dialed for, which the caller
// revalidated with hostreg.Registry.SameRegistration under the host lock
// immediately before this call: the registry entry name resolved to before
// ensureOnce folded this Manager's resolved executable path into the copy of
// the host it dialed. Storing that value — rather than re-reading the registry
// here — is what keeps identity pairing honest. A re-read is a TOCTOU: an
// update landing between the caller's recheck and this function would stamp a
// channel built from the pre-update entry with the post-update one, which
// MatchesRegistration then accepts for a row rendering the new configuration.
// The caller's capture cannot go stale in that way: the registry never mutates
// an inserted entry, so a later update only makes SameRegistration refuse the
// capture, never adopt it.
func (m *Manager) publishChannel(name string, ch *Channel, registration hostreg.Host) bool {
	// Write the identity before the channel becomes visible through the map
	// below, so no reader can find it there with an empty registration. The
	// manager mutex is left unnested from the registry's: nothing here reads the
	// registry.
	ch.reg = registration
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return false
	}
	m.chans[name] = ch
	return true
}

func (m *Manager) isClosed() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.closed
}

// beginEnsure registers an in-flight Ensure as a caller goroutine Close must
// wait for, unless Close already ran. The Add happens under the same mutex that
// sets closed — the ordering startSupervise uses — so Close's Wait cannot miss
// this call: once Close has released the lock no new Ensure can register, and
// every Ensure that registered is counted.
func (m *Manager) beginEnsure() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return false
	}
	m.ensureWG.Add(1)
	return true
}

func (m *Manager) clearChannel(name string) *Channel {
	m.mu.Lock()
	defer m.mu.Unlock()
	ch := m.chans[name]
	delete(m.chans, name)
	return ch
}

// isDevVersion reports whether v is an identity-less development build.
// buildinfo reports "dev" for any binary built without ldflags, so two dev
// builds cannot be told apart by it.
func isDevVersion(v string) bool {
	return v == "" || v == "dev"
}

// isDirtyVersion reports whether v carries buildinfo's dirty marker. The
// "-dirty" suffix names the commit a checkout started from, not the code that
// was compiled: two dirty checkouts at the same commit can carry different
// uncommitted changes and still report the same version, so equality on it
// proves nothing about the binaries matching.
func isDirtyVersion(v string) bool {
	return strings.HasSuffix(strings.TrimSpace(v), "-dirty")
}

// UnverifiableVersion reports whether v cannot prove two builds are the same
// code. An empty version and "dev" are identity-less by construction; a dirty
// version is a commit plus a marker rather than a content identity, so a host
// reporting the controller's own "<sha>-dirty" may be running a different dirty
// checkout of that commit.
//
// It is exported for evener/host/plan, which must apply the same rule the deploy
// paths do: deploy pipeline 08b §6 states that "a probed unverifiable revision
// (`dev` or dirty) always reads as outdated: restart follows".
func UnverifiableVersion(v string) bool {
	return isDevVersion(v) || isDirtyVersion(v)
}

// Preflight runs host's non-interactive preflight now — the same probe series
// the attach path runs, bounded by the manager's own attempt limit — and returns
// the facts it read. It is the ungated refresh evener/host/plan builds from
// (deploy pipeline 08b §6 step 1): a plan must read the host's facts for itself
// rather than trust a snapshot captured whenever the channel attached, because a
// token minted from arbitrarily old facts would carry a freshness term it never
// earned.
//
// It is an SSH command execution, not a probe of the AppWire channel: it neither
// needs nor takes the per-host gate, exactly as §6 step 1 requires. The returned
// Preflight carries no timestamp of its own — the caller stamps the instant the
// call returned, which is when these values were true.
func (m *Manager) Preflight(ctx context.Context, host hostreg.Host) (Preflight, error) {
	preflightCtx, cancel := context.WithTimeout(ctx, m.opts.attemptLimit())
	defer cancel()
	return m.preflight(preflightCtx, host)
}

// hostBuildDiffers reports whether the host's known on-disk build is a build other
// than the one this controller expects to find there. An unreadable contract
// carries no build at all, so it is not a difference to report: the launch-contract
// gates handle a host that could not answer.
//
// Every place that compares the host's build against the controller's asks this,
// so the rule has one expression: when the attach stopped being gated on the build
// version, four copies of it had to be found and reconsidered, and the copies that
// were missed were exactly the ones that kept refusing.
func hostBuildDiffers(facts Preflight, expected string) bool {
	return facts.LaunchCheckKnown && facts.Version != expected
}

// canBuild reports whether the primary cross-compile + push path is available: a
// build source (or an injected BuildBinary) is configured.
func (m *Manager) canBuild() bool {
	return m.opts.BuildBinary != nil || strings.TrimSpace(m.opts.BuildSource) != ""
}

// canDeploy reports whether the controller can install its own build on a host
// at all: either the primary push path is available, or the installer fallback
// can pin a published artifact for this controller's build channel. A dev/dirty
// controller with no build source has neither, so a version difference cannot be
// converged here — under the attach rule that is not a refusal: the host keeps its
// own build and attaches, and ensureOnce reports the difference. What such a
// controller still refuses terminally is a protocol or launch-contract failure,
// which no deploy could have fixed.
//
// This answers "is a deploy path configured", not "will the configured path
// accept this build": a dirty controller with a build source reaches deploy,
// which refuses it terminally (ErrControllerDirty) instead of returning false
// here — returning false would let the decision ladder attach to a host whose
// code equality the dirty version cannot prove. A dirty controller deploying its
// own executable (Options.OwnExecutable) is accepted by deploy: those bytes are
// the controller's build by construction, so there is no reproduction proof to
// make (though for a host on another target that source hands over to the
// installer fallback, or refuses terminally when the fallback has nothing to
// pin: ErrOwnExecutableCannotServe). And a
// controller with deploying turned off (Options.DeployDisabled) has no deploy
// path at all, so it is false before even the installer fallback is considered:
// -no-deploy must not let a release or snapshot controller quietly install a
// published artifact.
func (m *Manager) canDeploy() bool {
	if m.opts.DeployDisabled {
		return false
	}
	if m.canBuild() {
		return true
	}
	_, err := installerRefFor(buildinfo.BuildChannel(), buildinfo.ReleaseTag, buildinfo.GitDirty, m.installerRemedy())
	return err == nil
}

// deployRemedy is the remedy clause a deploy refusal appends: the embedder's
// text when it supplied any, else the library's own sentence for that refusal.
// See Options.DeployHelp.
func (m *Manager) deployRemedy(libraryDefault string) string {
	if help := strings.TrimSpace(m.opts.DeployHelp); help != "" {
		return help
	}
	return libraryDefault
}

// deployHelp is the remedy clause the refusals that have nothing to install
// append: the missing-executable preflight refusal, and the installer fallbacks
// through installerRemedy. The default is what an embedder with no flags to name
// gets, so an unconfigured hub that also supplies no help is refused exactly as it
// was before this field existed.
func (m *Manager) deployHelp() string {
	return m.deployRemedy("set Options.BuildSource")
}

// installerRemedy is the remedy clause the installer-path refusals append. Its
// default names the option an embedder sets directly, which is the right text
// when there are no CLI flags to name; a hub supplies Options.DeployHelp
// instead, so an operator is told which flags to set rather than an internal
// field they cannot act on.
func (m *Manager) installerRemedy() string {
	return m.deployRemedy("use the atomic push path or Options.BuildBinary")
}

// unstampedRemedy is the remedy clause the post-phase build-identity refusal
// appends (deployedBuildNotStamped). Its default names what an embedder can do
// directly — supply a matching artifact or a build source — which is the right
// text when there are no CLI flags to name; a hub supplies Options.DeployHelp
// instead, so an operator is told which flags to set rather than an internal
// field they cannot act on.
func (m *Manager) unstampedRemedy() string {
	return m.deployRemedy("supply an artifact built from this controller's tree, or a build source")
}

// resolvedTarget returns the executable path this Manager resolved for name on
// an earlier attempt, or "" when none has been recorded.
func (m *Manager) resolvedTarget(name string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.resolvedTargets[name]
}

// applyResolvedTarget fills host.EvenerPath from the executable path this
// Manager already resolved for the host, when the registry configured none. A
// configured evener_path always wins. ensureOnce applies it twice for one
// reason: preflight can discover and record the installer-default binary during
// the very attempt that needs to address it (probeInstallerDefaultExecutable →
// publishDiscoveredTarget), and a host.EvenerPath that stays empty there makes
// channelArgv build the bridge from the bare word `evener`, which a
// non-interactive PATH need not carry.
func (m *Manager) applyResolvedTarget(host *hostreg.Host) {
	if strings.TrimSpace(host.EvenerPath) != "" {
		return
	}
	if p := m.resolvedTarget(host.Name); p != "" {
		host.EvenerPath = p
	}
}

// setResolvedTarget records the executable path this Manager resolved for name.
// It carries a deploy target (or a discovered install) across attempts, so a
// later Ensure — or the supervisor's reconnect, which starts from the original
// registry host — addresses the installed binary instead of a bare `evener` the
// non-interactive PATH may not carry.
func (m *Manager) setResolvedTarget(name, target string) {
	if target == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.resolvedTargets == nil {
		m.resolvedTargets = map[string]string{}
	}
	m.resolvedTargets[name] = target
}

// publishDiscoveredTarget selects the installation to probe after discovery.
// Ownership and publication share deploymentRecorder's lock, so a delayed probe
// cannot overwrite a newly owned target or return facts from another installation.
func (m *Manager) publishDiscoveredTarget(host hostreg.Host, target string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pendingRestarts[host.Name].active() {
		if strings.TrimSpace(host.EvenerPath) != "" {
			return host.EvenerPath
		}
		return m.resolvedTargets[host.Name]
	}
	if m.resolvedTargets == nil {
		m.resolvedTargets = map[string]string{}
	}
	m.resolvedTargets[host.Name] = target
	return target
}

// pendingRestart returns the restart a failed or unverified restart recorded, or
// the zero value when there is none.
func (m *Manager) pendingRestart(name string) pendingRestartState {
	m.mu.Lock()
	defer m.mu.Unlock()
	pending := m.pendingRestarts[name]
	pending.nextEnv = slices.Clone(pending.nextEnv)
	if pending.selected != nil {
		owner := pending.selected.clone()
		pending.selected = &owner
	}
	return pending
}

func (p pendingRestartState) active() bool {
	// start is retained on its own by RetainStartupRecoveryForOperation: an
	// ad-hoc hub that crashed after an in-place restart has no selected owner
	// or command left to record, but the next reconnect must still recover it.
	return p.selected != nil || p.command != "" || p.deployment || p.start
}

// Equal build labels do not prove an interrupted write installed its bytes.
// Replay an unacknowledged write before settling or restarting its deployment.
// A recorded deployment that is also authorized to restart owns its requested
// build, so an older or unparsable protocol on disk is part of that unfinished
// effect and replays the write. A newer protocol is never overwritten, and a
// deploy-only record keeps its ownership instead: each surfaces the contract
// refusal and waits for an explicit Restart or a controller update.
func (p pendingRestartState) needsDeployment(facts Preflight) bool {
	if p.deployment && facts.LaunchCheckKnown && appwire.NewerProtocolVersion(facts.Protocol) {
		return false
	}
	return p.deployment && (!p.writeAcknowledged || facts.ExecutableMissing || facts.Version != p.expectedVersion ||
		(p.restart && facts.LaunchCheckKnown && facts.Protocol != appwire.ProtocolVersion))
}

func (p pendingRestartState) completedBy(running hubIdentity, facts Preflight) bool {
	return p.active() && !p.needsDeployment(facts) && running.version == p.expectedVersion &&
		hubBuildSHAMatches(running.gitSHA, p.expectedGitSHA) &&
		(p.start || running.differentProcessFrom(p.replaced))
}

// A saved command has no authority to install its target or adopt different
// bytes. Check fresh disk facts only after a completed effect could settle.
func (p pendingRestartState) validateExecutable(name string, facts Preflight) error {
	if p.active() && !p.deployment && facts.LaunchCheckKnown && facts.Version != "" &&
		p.expectedVersion != "" && facts.Version != p.expectedVersion {
		return fmt.Errorf("%w: %w: host %q executable reports %q, pending launch requires %q; restore the requested executable before retrying",
			ErrPendingLaunchDrift, ErrVersionMismatch, name, facts.Version, p.expectedVersion)
	}
	return nil
}

// Before the first restart command, a fresh probe may fill an unknown predecessor.
// After a command could have run, only the original identity can prove replacement.
func (p pendingRestartState) restartPredecessor(running hubIdentity) hubIdentity {
	if p.command == "" && p.replaced.startedAt.IsZero() {
		return running
	}
	return p.replaced
}

func (m *Manager) deploymentIntent(restart bool, replaced hubIdentity) pendingRestartState {
	return pendingRestartState{deployment: true, restart: restart, replaced: replaced,
		expectedVersion: m.opts.controllerVersion(), expectedGitSHA: snapshotPinGitSHA()}
}

// Record only once source validation has reached a remote write. Source refusal
// cannot leave a compatible host waiting for an operation that never began.
func (m *Manager) deploymentRecorder(name string, intent pendingRestartState) func(string) error {
	return m.deploymentRecorderWithSpec(name, intent, false)
}

func (m *Manager) deploymentRecorderWithSpec(name string, intent pendingRestartState, skipOwnerProbe bool) func(string) error {
	return func(target string) error {
		if err := m.checkEffectBinding(intent.binding); err != nil {
			return err
		}
		m.recordDeploymentWithSpec(name, intent, target, skipOwnerProbe)
		return nil
	}
}

// DeployDisabled reports whether this manager was configured with deploying
// turned off (--no-deploy), so every deploy path enforces the same policy.
func (m *Manager) DeployDisabled() bool {
	return m != nil && m.opts.DeployDisabled
}

// PushesOwnExecutable reports whether this manager's selected deploy source is
// the controller's own running executable, whose on-disk drift blocks push
// plans until the controller restarts.
func (m *Manager) PushesOwnExecutable() bool {
	return m != nil && m.ownExecutableIsStagingPath()
}

// OwnExecutableDrifted reports whether the exact canonical executable that
// push will stage has drifted from the running controller.
func (m *Manager) OwnExecutableDrifted() bool {
	return m != nil && m.opts.OwnExecutableDrifted != nil && m.opts.OwnExecutableDrifted()
}

// HasExplicitDeploySource reports whether an operator explicitly pinned a
// deploy source (-deploy-binary or -build-source), so a target mismatch
// refuses terminally rather than silently falling back to a published channel.
func (m *Manager) HasExplicitDeploySource() bool {
	return m != nil && (strings.TrimSpace(m.opts.BuildSource) != "" || (m.opts.BuildBinary != nil && !m.opts.OwnExecutable))
}

// recordDeploymentWithSpec records a write at the boundary. A skipOwnerProbe
// intent carries no selected owner: an in-place restart was requested from the
// live hub, so inheriting an earlier Ensure owner would make a fallback SSH
// restart replay stale ownership instead of resolving the running hub afresh.
func (m *Manager) recordDeploymentWithSpec(name string, intent pendingRestartState, target string, skipOwnerProbe bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	previous := m.pendingRestarts[name]
	if skipOwnerProbe {
		intent.selected = nil
		intent.command = ""
		intent.skipOwnerProbe = true
	} else {
		intent.selected = previous.selected
		if intent.replaced.startedAt.IsZero() && previous.selected != nil && previous.command != "" {
			intent.replaced, _ = identityFromReport(previous.selected.report)
		}
		if intent.restart && previous.selected != nil {
			intent.command = previous.command
			intent.start = previous.start
		}
	}
	intent.writeAcknowledged = false
	intent.installTarget = target
	// The canonical write destination can differ from the discovered launch
	// spelling. Recovery must keep addressing the retained selected owner.
	launch := target
	if intent.selected != nil {
		launch = intent.selected.host.EvenerPath
	}
	m.resolvedTargets[name] = launch
	m.pendingRestarts[name] = intent
}

// stampPendingRestartVersion updates an active deployment intent's expected
// build to the verified commit a confirmed channel-based deploy actually
// installed, clearing a snapshot commit pin that the accepted build supersedes.
func (m *Manager) stampPendingRestartVersion(name, version string) {
	if version == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	pending := m.pendingRestarts[name]
	if !pending.active() {
		return
	}
	pending.expectedVersion = version
	pending.expectedGitSHA = ""
	m.pendingRestarts[name] = pending
}

func (m *Manager) acknowledgeDeployment(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	pending := m.pendingRestarts[name]
	pending.writeAcknowledged = true
	m.pendingRestarts[name] = pending
}

// authorizeDeploymentRestart promotes only an existing installation intent in
// response to explicit Restart. A matching acknowledged write still needs this
// authority to start a stopped target; every other recorded fact stays intact.
func (m *Manager) authorizeDeploymentRestart(name string) pendingRestartState {
	m.mu.Lock()
	defer m.mu.Unlock()
	pending := m.pendingRestarts[name]
	if pending.deployment {
		pending.restart = true
		m.pendingRestarts[name] = pending
	}
	return pending
}

// storePendingRestart replaces the host's pending intent. Rolling back a refused
// attempt stores the intent it replaced.
func (m *Manager) storePendingRestart(name string, pending pendingRestartState) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pendingRestarts[name] = pending
}

func (m *Manager) clearPendingRestart(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.pendingRestarts, name)
}

// restoreChannel re-maps ch as name's channel unless Close already ran, giving
// the slot back to a channel whose supervisor is still blocked on the host lock.
// It reports whether the slot was restored.
func (m *Manager) restoreChannel(name string, ch *Channel) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return false
	}
	m.chans[name] = ch
	return true
}

func (m *Manager) logf(format string, args ...any) {
	if m.opts.Logger != nil {
		m.opts.Logger(format, args...)
	}
}

func (m *Manager) emit(ev Event) {
	m.logf("sshconn: host %s state=%s kind=%s err=%v", ev.Host, ev.State, ev.Kind, ev.Err)
	if m.opts.OnEvent != nil {
		m.opts.OnEvent(ev)
	}
}

func (m *Manager) stateEvent(name string, s State) {
	m.emit(Event{Host: name, Kind: EventState, State: s})
}

func (m *Manager) stateEventWithErr(name string, s State, err error) {
	m.emit(Event{Host: name, Kind: EventState, State: s, Err: err})
}

func (m *Manager) attachEvent(name string, ch *Channel, s State) {
	// Record the outstanding Attached before the callback runs: Close has to see
	// it as soon as a consumer does, so it can pair the events.
	m.mu.Lock()
	m.announced[name] = ch
	m.mu.Unlock()
	ev := Event{Host: name, Kind: EventAttached, State: s}
	// Stamp the registration the channel was dialed for. The channel's own
	// copy is the identity its supervisor reconnects, so a consumer that
	// records it can later tell whether the live registration is still the
	// one it stored.
	if ch != nil {
		ev.Generation = ch.host.Generation
		ev.IncarnationID = ch.host.IncarnationID
	}
	m.emit(ev)
}

func (m *Manager) detachEvent(name string, s State) {
	m.mu.Lock()
	delete(m.announced, name)
	m.mu.Unlock()
	m.emit(Event{Host: name, Kind: EventDetached, State: s})
}

// claimAnnounced clears and reports whether ch is the channel whose Attached has
// no matching Detached yet. Close uses it so a channel it tears down after its
// Detached was already emitted (a replacement retired as Close raced it) is not
// announced as detached twice.
func (m *Manager) claimAnnounced(name string, ch *Channel) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.announced[name] != ch {
		return false
	}
	delete(m.announced, name)
	return true
}

func (m *Manager) failedEvent(name string, err error) {
	m.emit(Event{Host: name, Kind: EventFailed, State: StateDisconnected, Err: err})
}
