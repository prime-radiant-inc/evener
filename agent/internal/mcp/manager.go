package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/mcphttp"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolname"
	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/llm"
)

// Manager manages connections to external MCP servers.
type Manager struct {
	conns []conn
	// client is the shared *mcpsdk.Client every conn's sessions are connected
	// with, kept so RetryFailed can connect a server whose first connect failed
	// (its conn has no session, so the lazy reconnect in a registered tool's
	// closure cannot reach it).
	client *mcpsdk.Client
	// auth supplies the shared origin-scoped OAuth authenticator for every
	// OAuth-eligible http/sse server this manager connects, and backs the
	// credential/challenge fingerprint comparisons that trigger auth-driven
	// session replacement.
	auth *mcpauth.Authenticator

	// OnReconnect, if set, is called after a conn's lazy reconnect (Task 8)
	// successfully swaps in a healed session, with that server's configured
	// name. It is nil unless a caller wires it up (initMCP wires it to a
	// recovery diagnostic); most tests never set it, so every call site guards
	// it with a nil check. Exported (unlike conns) because it must be settable
	// from outside the package — initMCP lives in package agent.
	//
	// A first-connect recovery (RetryFailed) reports through its own return
	// value instead: its caller asked for the attempt and needs the tool names
	// it registered, and a dropped-connection notice would misdescribe a server
	// that never had a connection to drop.
	OnReconnect func(name string)
}

type conn struct {
	name string
	cfg  mcpconfig.ServerConfig
	dial func(context.Context) (mcpsdk.Transport, error) // re-dials a fresh transport; set for every conn, even ones whose initial connect failed, so a later reconnect (Task 8) always has something to call
	// client is the shared *mcpsdk.Client used to Connect this conn's
	// sessions — the initial connect, any later reconnect (Task 8), and a
	// retry of a conn whose initial connect failed (RetryFailed).
	client    *mcpsdk.Client
	session   *mcpsdk.ClientSession
	tools     []llm.ToolDefinition // namespaced: servername__toolname
	origNames map[string]string    // sanitized namespaced name → original MCP tool name
	status    string               // "connected" / "degraded" / "failed" / "needs_auth"
	lastErr   error
	lastErrAt time.Time

	// connectFailed marks a conn whose initial connect failed and that has not
	// connected since, so RetryFailed knows a dial is what heals it. A conn
	// that failRegister demoted stays false: its tools were discovered and
	// refused, and another dial would discover the same ones.
	connectFailed bool
	// toolsRegistered records whether registerConn has registered this conn's
	// discovered tools into the session registry, so RetryFailed knows whether
	// reconnecting a needs_auth conn after a credential change should register
	// tools or only swap the underlying session.
	toolsRegistered bool
	// pendingRegister marks tools installed by commit() during RetryFailed
	// that have not yet been registered into the session registry, keeping
	// ToolDefinitions from advertising unregistered closures.
	pendingRegister bool

	// mu guards session, status, lastErr, lastErrAt, closed, backoffUntil,
	// connectFailed, and reconnecting against concurrent access between Close(), a
	// reconnect swap (Task 8), and Servers(). Because conn embeds a mutex, it
	// must never be copied by value once it lives in Manager.conns — every
	// access goes through a pointer (&mgr.conns[i]), never a `range
	// mgr.conns` value copy.
	mu     sync.Mutex
	closed bool
	// backoffUntil gates lazy reconnect attempts (Task 8): its zero value
	// means "a reconnect may be attempted immediately" (every conn starts
	// this way). reconnect resets it to time.Now().Add(reconnectBackoff)
	// after every attempt it makes, success or failure, so a burst of calls
	// against a still-flaky server doesn't redial on every single one.
	backoffUntil time.Time
	// reconnecting marks that a dial is currently in flight for this conn. It
	// is set under c.mu before the lock is released for the (lock-free) dial,
	// and cleared under c.mu once that attempt completes, success or
	// failure. Without it, two calls that hit ErrConnectionClosed at nearly
	// the same moment can both pass the closed/backoffUntil gate —
	// backoffUntil is only updated once a dial finishes, so a second
	// concurrent caller sees the same gate state the first one did — and
	// both dial and swap: the second commit then displaces and closes the
	// first's freshly-committed session, silently invalidating a session the
	// first caller was already told (ok=true) to retry against. reconnecting
	// makes a second concurrent caller bail out immediately instead of
	// racing its own redundant dial.
	reconnecting bool
	// flight tracks an in-flight dial so concurrent prepareCallSession callers
	// can wait on its completion instead of failing spuriously while
	// reconnecting is true. Guarded by mu.
	flight *reconnectFlight
	// onWaitReplacement, when set by a test, runs right before a caller waits
	// on flight.done. Production leaves it nil.
	onWaitReplacement func()

	// now, when set, overrides time.Now() for backoff-window comparisons —
	// a test seam only (see newManagerWithClock in the tests). Production conns never set
	// it; clock() falls back to time.Now() so every existing conn literal
	// (including test fixtures that construct conn{} directly) keeps working
	// unchanged.
	now func() time.Time

	// lifeCancel owns the current session's transport lifetime. It is created
	// for each connection attempt, stays live after a successful connect (so
	// an SSE hanging GET stream or streamable connection outlives connectOne),
	// and is canceled when the session is displaced or Close runs.
	lifeCancel context.CancelFunc

	// authErr caches the typed auth refusal that marked this connection
	// needs_auth, with authFingerprint recording the store fingerprint at that
	// point. An unchanged fingerprint returns the cached error without
	// touching the session; a changed fingerprint replaces the session before
	// the next call.
	authErr         *mcpauth.AuthError
	authFingerprint string
	// latched marks a connection whose SDK session cannot be reused after an
	// auth refusal (legacy SSE write latch or terminal SDK failure). A latched
	// connection whose last refusal was insufficient_scope needs a replacement
	// before the next call even when the credential fingerprint is unchanged.
	latched             bool
	needsReplacement    bool
	failedReplacement   bool
	failedReplacementFP string
	// authObserver records typed auth refusals seen on background GET
	// streams, where the SDK discards the error type while failing the
	// session. Nil on direct test conns and non-HTTP transports.
	authObserver *authRefusalObserver
	// fingerprint returns the current credential/challenge store fingerprint
	// for this connection's configured endpoint. Nil on direct test conns.
	fingerprint func() string
}

type reconnectFlight struct {
	done chan struct{}

	mu       sync.Mutex
	live     int
	canceled bool
	cancel   context.CancelFunc

	ok  bool
	err error
}

func newReconnectFlight(cancel context.CancelFunc) *reconnectFlight {
	return &reconnectFlight{
		done:   make(chan struct{}),
		live:   1,
		cancel: cancel,
	}
}

// tryJoin registers another live caller on an active flight while c.mu is held.
// It returns false once all prior callers have left and canceled the flight.
func (f *reconnectFlight) tryJoin() bool {
	if f == nil {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.canceled || f.live <= 0 {
		return false
	}
	f.live++
	return true
}

// leave unregisters one caller from the flight. When abandon is true and this
// was the last live caller, it cancels the flight context and returns true so
// the caller can wait for the flight goroutine to finish cleanup.
func (f *reconnectFlight) leave(abandon bool) bool {
	if f == nil {
		return false
	}
	f.mu.Lock()
	f.live--
	last := f.live == 0
	if last && abandon {
		f.canceled = true
	}
	cancel := f.cancel
	f.mu.Unlock()
	if last && abandon && cancel != nil {
		cancel()
		return true
	}
	return false
}

// abort cancels the flight's context and marks it canceled so no later caller
// can join it. Manager.Close uses it to stop an active dial before waiting for
// the flight goroutine to finish.
func (f *reconnectFlight) abort() {
	if f == nil {
		return
	}
	f.mu.Lock()
	f.canceled = true
	cancel := f.cancel
	f.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// clock returns c.now() if the test seam is set, else time.Now(). Reads
// under c.mu are unaffected — clock() takes no lock of its own.
func (c *conn) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// ServerOutcome reports a per-server failure at one assembly stage. Stage is
// "connect" (transport build, connect handshake, or tools/list) or "register".
type ServerOutcome struct {
	Name  string
	Stage string
	Err   error
}

// failedConn builds a conn recording a connect-stage failure for cfg. session,
// tools, and origNames stay at their zero values: a failed conn has no live
// session and contributes no tools to ToolDefinitions/RegisterTools. dial is
// still stored — and connectFailed records that a dial is what heals it — so
// RetryFailed can connect the server again later in the session.
func failedConn(cfg mcpconfig.ServerConfig, dial func(context.Context) (mcpsdk.Transport, error), err error) conn {
	return failedConnWithAuth(cfg, dial, err, nil, "")
}

func failedConnWithAuth(cfg mcpconfig.ServerConfig, dial func(context.Context) (mcpsdk.Transport, error), err error, observer *authRefusalObserver, preDialFP string) conn {
	status := "failed"
	var typedAuth *mcpauth.AuthError
	if primary, combined := extractAuthErrors(err); combined != nil {
		err = combined
		if primary.Kind.NeedsUserAuth() {
			status = "needs_auth"
			typedAuth = primary
		}
	}
	authFP := observer.latestFingerprint()
	if authFP == "" {
		authFP = preDialFP
	}
	observer.fenceTeardown()
	return conn{
		name:            cfg.Name,
		cfg:             cfg,
		dial:            dial,
		status:          status,
		connectFailed:   dial != nil,
		lastErr:         err,
		lastErrAt:       time.Now(),
		authErr:         typedAuth,
		authFingerprint: authFP,
	}
}

// NewManager connects to all configured MCP servers concurrently and
// discovers their tools, namespacing them. Each server's transport build,
// connect, and tools/list run in their own goroutine under their own 10s
// timeout (derived from ctx), so one slow or hung server cannot delay or
// starve the others. It does not abort the batch when one server's transport
// build, connect, or tools/list fails: a conn is retained for every config
// (failed ones with status "failed" and no session), and each such failure is
// reported in the returned []ServerOutcome with Stage "connect". The manager
// is nil only when configs is empty. dials is optional: when nil, or when
// dials[i] is absent, config i dials its transport via the production
// closure (transportForConfigWithEnv). When provided (for testing, or a hermetic
// in-memory fake), dials[i] corresponds to configs[i]. Every conn stores the
// dial closure it used — including a conn whose initial connect failed — so
// a later reconnect (Task 8) can call it again.
//
// conns is preallocated to len(configs) and each goroutine writes exactly one
// index (mgr.conns[i], matching configs[i]), so the result is always in
// config order regardless of which server's connect finishes first — no
// mutex is needed on conns itself, since every index has exactly one writer
// and mgr.conns is only read after wg.Wait() establishes happens-before.
func NewManager(ctx context.Context, configs []mcpconfig.ServerConfig, dials []func(context.Context) (mcpsdk.Transport, error), opts ...Option) (*Manager, []ServerOutcome) {
	if len(configs) == 0 {
		return nil, nil
	}

	var o managerOptions
	for _, apply := range opts {
		apply(&o)
	}

	client := mcpsdk.NewClient(&mcpsdk.Implementation{
		Name:    "evener",
		Version: "v1",
	}, nil)

	mgr := &Manager{conns: make([]conn, len(configs)), client: client, auth: o.auth}
	var wg sync.WaitGroup
	wg.Add(len(configs))
	for i, cfg := range configs {
		dial := productionDialWithAuth(cfg, o.wrapper, o.auth)
		if dials != nil && i < len(dials) {
			dial = dials[i]
		}
		var preDialFP string
		if cfg.OAuthEligible() {
			preDialFP = mgr.authFingerprint(cfg.URL)
		}
		go func(i int, cfg mcpconfig.ServerConfig, dial func(context.Context) (mcpsdk.Transport, error), preDialFP string) {
			defer wg.Done()
			mgr.conns[i] = connectOneWithFingerprint(ctx, client, cfg, dial, preDialFP)
		}(i, cfg, dial, preDialFP)
	}
	wg.Wait()
	for i := range mgr.conns {
		c := &mgr.conns[i]
		c.mu.Lock()
		if configs[i].OAuthEligible() {
			endpoint := configs[i].URL
			c.fingerprint = func() string { return mgr.authFingerprint(endpoint) }
		}
		var observer *authRefusalObserver
		if c.status == "connected" {
			observer = c.authObserver
		}
		c.mu.Unlock()
		c.attachAuthObserver(observer)
	}

	var outcomes []ServerOutcome
	for i := range mgr.conns {
		c := &mgr.conns[i]
		c.mu.Lock()
		status := c.status
		lastErr := c.lastErr
		c.mu.Unlock()
		if status != "connected" {
			outcomes = append(outcomes, ServerOutcome{Name: c.name, Stage: "connect", Err: lastErr})
		}
	}

	return mgr, outcomes
}

// connectOne dials a transport via dial, connects to a single MCP server, and
// discovers its tools — all bounded by a 10s timeout derived from ctx. Any
// failure dialing, connecting, or listing tools yields a "failed" conn
// recording the error; NewManager turns that into a connect-stage
// ServerOutcome. dial is stored on the returned conn regardless of outcome.
func connectOne(ctx context.Context, client *mcpsdk.Client, cfg mcpconfig.ServerConfig, dial func(context.Context) (mcpsdk.Transport, error)) conn {
	return connectOneWithFingerprint(ctx, client, cfg, dial, "")
}

func connectOneWithFingerprint(ctx context.Context, client *mcpsdk.Client, cfg mcpconfig.ServerConfig, dial func(context.Context) (mcpsdk.Transport, error), preDialFP string) conn {
	lifetime, lifeCancel, stopSetup := startConnectionLifetime(ctx)
	setupCtx, setupCancel := context.WithTimeout(ctx, connectSetupTimeout)
	defer setupCancel()

	transport, err := dial(setupCtx)
	if err != nil {
		stopSetup()
		lifeCancel()
		return failedConnWithAuth(cfg, dial, err, nil, preDialFP)
	}
	transport, observer := instrumentAuthRefusal(transport)
	if err := lifetime.Err(); err != nil {
		stopSetup()
		lifeCancel()
		return failedConnWithAuth(cfg, dial, err, observer, preDialFP)
	}

	// Connect and tools/list run on the lifetime context so a successful setup
	// leaves an SSE hanging GET stream alive; the setup watchdog cancels that
	// context if the whole setup exceeds its deadline.
	session, err := connectAndRelease(lifetime, client, transport)
	if err != nil {
		err = observedAuthError(err, observer)
		stopSetup()
		lifeCancel()
		return failedConnWithAuth(cfg, dial, err, observer, preDialFP)
	}

	// Discover tools from the server.
	result, err := session.ListTools(lifetime, nil)
	if err != nil {
		err = observedAuthError(err, observer)
		stopSetup()
		lifeCancel()
		_ = session.Close()
		return failedConnWithAuth(cfg, dial, err, observer, preDialFP)
	}
	stopSetup()
	if err := lifetime.Err(); err != nil {
		err = observedAuthError(err, observer)
		lifeCancel()
		_ = session.Close()
		return failedConnWithAuth(cfg, dial, err, observer, preDialFP)
	}
	if refusal := observer.takePending(); refusal != nil && refusal.err != nil {
		lifeCancel()
		_ = session.Close()
		return failedConnWithAuth(cfg, dial, refusal.err, observer, preDialFP)
	}

	var tools []llm.ToolDefinition
	origNames := make(map[string]string, len(result.Tools))
	for _, t := range result.Tools {
		namespacedName := sanitizeToolName(cfg.Name + "__" + t.Name)
		origNames[namespacedName] = t.Name
		params := mcpSchemaToParams(t.InputSchema)
		tools = append(tools, llm.ToolDefinition{
			Name:        namespacedName,
			Description: t.Description,
			Parameters:  params,
		})
	}

	authFP := observer.latestFingerprint()
	if authFP == "" {
		authFP = preDialFP
	}
	return conn{
		name:            cfg.Name,
		cfg:             cfg,
		dial:            dial,
		client:          client,
		session:         session,
		tools:           tools,
		origNames:       origNames,
		status:          "connected",
		lifeCancel:      lifeCancel,
		authFingerprint: authFP,
		authObserver:    observer,
	}
}

// startConnectionLifetime creates a connection-owned lifetime context detached
// from parent cancellation while preserving its values. The returned stop
// function disarms the setup deadline and parent-cancellation watchers after a
// successful setup; lifeCancel remains the caller's way to tear the transport
// down later.
func startConnectionLifetime(parent context.Context) (context.Context, context.CancelFunc, func()) {
	deadline := time.Now().Add(connectSetupTimeout)
	if parentDeadline, ok := parent.Deadline(); ok && parentDeadline.Before(deadline) {
		deadline = parentDeadline
	}
	setupCtx, setupCancel := context.WithDeadline(parent, deadline)
	setupPhase := mcphttp.NewSetupPhase(setupCtx)
	baseLifetime, lifeCancel := context.WithCancel(mcphttp.WithSetupPhase(context.WithoutCancel(parent), setupPhase))
	lifetime := &setupLifetimeContext{Context: baseLifetime, setupCtx: setupCtx}
	// Callbacks and stop synchronize on stopMu so stopSetup returning with a
	// live lifetime guarantees no setup-deadline or parent cancellation can
	// fire afterwards.
	var stopMu sync.Mutex
	stopped := false
	cancelForSetup := func() {
		stopMu.Lock()
		if !stopped {
			lifeCancel()
		}
		stopMu.Unlock()
	}
	stopWatch := context.AfterFunc(setupCtx, cancelForSetup)
	if setupCtx.Err() != nil {
		cancelForSetup()
	}
	return lifetime, lifeCancel, func() {
		stopMu.Lock()
		stopped = true
		stopMu.Unlock()
		setupPhase.Disarm()
		stopWatch()
		setupCancel()
	}
}

// setupLifetimeContext keeps the connection lifetime's error aligned with the
// setup context while a setup deadline is what canceled it, so callers see
// context.DeadlineExceeded rather than context.Canceled.
type setupLifetimeContext struct {
	context.Context
	setupCtx context.Context
}

func (c *setupLifetimeContext) Err() error {
	if err := c.Context.Err(); err != nil {
		if setupErr := c.setupCtx.Err(); setupErr != nil {
			return setupErr
		}
		return err
	}
	return nil
}

// releaseChildEnvChannel closes the private child-env fd the sandbox attached
// to a stdio transport's command. It is a no-op for a remote transport and for
// a spawn that needed no child env (the command carries no extra files then).
func releaseChildEnvChannel(t mcpsdk.Transport) {
	ct, ok := t.(*mcpsdk.CommandTransport)
	if !ok || ct.Command == nil {
		return
	}
	for _, f := range ct.Command.ExtraFiles {
		_ = f.Close()
	}
	ct.Command.ExtraFiles = nil
}

// connectAndRelease starts transport and connects to it, then closes this
// process's copy of the private child-env fd the sandbox attached to the
// transport's command. Connect has started the launcher by then, and the
// launcher owns its own copy of the fd from the exec on, so the parent's copy
// is dead weight — one leaked fd per stdio server for the session's lifetime if
// it were left open. Every connect site goes through here, on success and on
// error alike: a launcher that started and then failed still inherited the fd.
func connectAndRelease(ctx context.Context, client *mcpsdk.Client, transport mcpsdk.Transport) (*mcpsdk.ClientSession, error) {
	if err := ctx.Err(); err != nil {
		releaseChildEnvChannel(transport)
		return nil, err
	}
	session, err := client.Connect(ctx, transport, nil)
	releaseChildEnvChannel(transport)
	return session, err
}

// Option configures NewManager. It is the non-breaking seam for threading a
// sandbox kernel wrapper into the stdio-transport spawn without disturbing the
// manager's existing callers.
type Option func(*managerOptions)

type managerOptions struct {
	wrapper *sandbox.Wrapper
	auth    *mcpauth.Authenticator
}

// WithSandboxWrapper confines every stdio MCP server this manager spawns to the
// session's sandbox policy (kernel wrap + env floor + fd hygiene). A nil wrapper
// is a no-op, so a non-sandboxed session behaves exactly as before.
func WithSandboxWrapper(w *sandbox.Wrapper) Option {
	return func(o *managerOptions) { o.wrapper = w }
}

// WithMCPAuth supplies the shared origin-scoped OAuth authenticator used for
// OAuth-eligible http and sse servers and for credential/challenge fingerprint
// comparisons. A nil authenticator leaves static-header and stdio behavior
// unchanged.
func WithMCPAuth(auth *mcpauth.Authenticator) Option {
	return func(o *managerOptions) { o.auth = auth }
}

// productionDial returns the default dial factory for cfg: build a fresh
// transport via transportForConfigWithEnv on every call. NewManager uses this
// whenever the caller doesn't supply an explicit dials[i] — i.e., real,
// non-test use, and also real reconnects (Task 8), since transportForConfigWithEnv
// builds a brand-new transport each time it runs. When wrapper is non-nil, a
// stdio server's command is kernel-confined to the session sandbox before the
// transport hands it to the SDK.
func productionDial(cfg mcpconfig.ServerConfig, wrapper *sandbox.Wrapper) func(context.Context) (mcpsdk.Transport, error) {
	return productionDialWithEnvAuth(cfg, wrapper, os.Environ, nil)
}

// productionDialWithAuth is productionDial with the manager's shared OAuth
// authenticator threaded into the transport builder.
func productionDialWithAuth(cfg mcpconfig.ServerConfig, wrapper *sandbox.Wrapper, auth *mcpauth.Authenticator) func(context.Context) (mcpsdk.Transport, error) {
	return productionDialWithEnvAuth(cfg, wrapper, os.Environ, auth)
}

// productionDialWithEnv is productionDial's deterministic construction seam.
// Production always passes os.Environ; package-local tests can supply a fixed
// environment while exercising the same transport and sandbox wiring without
// observing the developer machine's process environment.
func productionDialWithEnv(cfg mcpconfig.ServerConfig, wrapper *sandbox.Wrapper, environ func() []string) func(context.Context) (mcpsdk.Transport, error) {
	return productionDialWithEnvAuth(cfg, wrapper, environ, nil)
}

func productionDialWithEnvAuth(cfg mcpconfig.ServerConfig, wrapper *sandbox.Wrapper, environ func() []string, auth *mcpauth.Authenticator) func(context.Context) (mcpsdk.Transport, error) {
	return func(ctx context.Context) (mcpsdk.Transport, error) {
		// MCP servers — stdio and remote (sse/http) alike — are trusted
		// infrastructure, so net=off does not sever them (kata 83pm). That holds
		// for config layers the model cannot write and for project servers the
		// launch authorized; a project stdio server a sandboxed delegate admitted
		// without authorization carries DenyNetworkException and is confined
		// ordinarily instead (see confineCommandUnderSandbox). Model-directed
		// egress (web_fetch/web_search) is unaffected and stays refused elsewhere.
		t, err := transportForConfigWithEnvAuth(cfg, environ, auth)
		if err != nil {
			return nil, err
		}
		if wrapper != nil {
			if ct, ok := t.(*mcpsdk.CommandTransport); ok && ct.Command != nil {
				// A sandbox whose host check has not answered starts no server.
				// A server starts once, at session start, so its start keeps
				// rechecking until the check answers or the connect's time
				// bound ends.
				if err := confirmSandboxForServer(ctx, wrapper); err != nil {
					return nil, err
				}
				if err := confineCommandUnderSandbox(ct.Command, cfg, wrapper, environ); err != nil {
					return nil, err
				}
			}
		}
		return t, nil
	}
}

// confirmSandboxForServer reruns the sandbox's host check until it answers or
// ctx ends, pausing between runs so a check that fails fast under load is not
// respawned back to back. It returns nil once the sandbox is confirmed, and the
// refusal otherwise: a definitive one at once, an unconfirmed one when ctx
// ends.
func confirmSandboxForServer(ctx context.Context, wrapper *sandbox.Wrapper) error {
	for {
		err := wrapper.Confirm(ctx)
		var refusal *sandbox.RefusalError
		if err == nil || !errors.As(err, &refusal) || refusal.Kind != sandbox.RefusalUnconfirmed {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(serverSandboxRecheckPause):
		}
	}
}

// serverSandboxRecheckPause spaces a server start's sandbox rechecks.
const serverSandboxRecheckPause = time.Second

// confineCommandUnderSandbox rewrites a stdio MCP server's *exec.Cmd so it runs
// inside the session sandbox: the bwrap invocation is prepended to the argv, the
// launcher's environment is rebuilt with secret hygiene + the sandbox floor, the
// server's configured cfg.Env is delivered to the CONFINED child alone, and
// ExtraFiles is emptied so the server inherits no evener fds beyond stdio.
//
// cmd.Env is the environment of the SANDBOX LAUNCHER, not of the server. bwrap
// and sandbox-exec are dynamically linked and read LD_PRELOAD, LD_LIBRARY_PATH,
// DYLD_INSERT_LIBRARIES and the rest from their own environment before any
// namespace, mount, or Seatbelt policy exists — and an MCP server's cfg.Env can
// come from a config layer a repository writes. It therefore never joins
// cmd.Env: the Confine*WithChildEnv methods hand it to the confined child over a
// private fd (bwrap --args, or a reader process after sandbox-exec's --), so
// neither the launcher's environment nor its argv carries the values.
//
// The parent environment is scrubbed of credential-named vars (evener's own
// provider key et al.), so an ambient secret never reaches the confined server,
// while an explicitly configured cfg.Env var — even a secret-named one, which is
// deliberate server configuration — still arrives through the child-env channel.
// The floor (ssh-agent handle, cloud creds, TMPDIR, cache redirect) is applied to
// the launcher env last, and the same base is what the child env layers over, so
// the confined server's effective environment is unchanged by where the
// assignments are applied.
//
// Which wrapper method applies is cfg.DenyNetworkException's question, and it is
// the whole trusted-infrastructure decision:
//
//   - The default is ConfineTrustedInfraWithChildEnv: the server's config came
//     from a layer the model cannot write (global, CLI, plugin) or from a project
//     layer the launch authorized, so it is trusted infrastructure (kata 83pm)
//     and keeps egress even at net=off.
//   - A project server a sandboxed delegate admitted WITHOUT launch
//     authorization (mcpconfig.DiscoverWithCLIOnlyAndEvidenceForProjectEnv) sets
//     DenyNetworkException, and gets the ordinary confinement instead, so net=off
//     severs its network while local tools keep working.
//
// Both methods wrap the argv and set cmd.Dir for Seatbelt the same way, so the
// filesystem confinement, exec floor, fd hygiene, and child-env delivery are
// identical either way. environ must return the parent environment to scrub.
// productionDial passes os.Environ; deterministic construction tests pass a
// fixed slice.
func confineCommandUnderSandbox(cmd *exec.Cmd, cfg mcpconfig.ServerConfig, w *sandbox.Wrapper, environ func() []string) error {
	// The floor must judge npm's project config from the directory the server
	// is confined to, not the session's launch dir.
	workingDir := w.Policy().Git.WorktreeRoot
	scrubbed := sandbox.ScrubSecretEnv(environ())
	// The launcher's environment holds only the scrubbed parent environment and
	// the floor. cfg.Env never joins it (see the doc comment above).
	launcherEnv := sandbox.ApplyEnvFloor(scrubbed, w.Policy(), w.SessionTmp(), workingDir)
	cmd.Env = launcherEnv
	// The child's environment is cfg.Env as the FLOOR leaves it behind the
	// confinement, so applying it there changes nothing the server observes: a
	// floor-dropped credential (the ssh-agent handle) is still dropped from it,
	// and a floor-redirected cache still carries the floor's value. It is
	// expressed as the DELTA from the launcher's own environment because the two
	// are not related by one: the floor derives assignments from the environment
	// it judges, so a configured npm_config_userconfig can move npm_config_cache
	// to a different scratch path, and it removes names a config supplied.
	var childEnv sandbox.ChildEnvDelta
	if len(cfg.Env) > 0 {
		childEnv = floorChildEnv(launcherEnv, sandbox.ApplyEnvFloor(
			mergeEnvInto(scrubbed, cfg.Env), w.Policy(), w.SessionTmp(), workingDir))
	}
	// fd hygiene first: a sandboxed MCP server inherits no evener fds beyond
	// stdio. The only extra fd it gains is the private child-env channel below,
	// which the launcher reads and this spawn site releases once it has started.
	cmd.ExtraFiles = nil
	// Confinement wraps the argv and, for Seatbelt, sets cmd.Dir to the worktree
	// so a macOS MCP server starts in the same directory a Linux (bwrap, via
	// --chdir) one does — sandbox-exec has no chdir flag.
	if cfg.DenyNetworkException {
		return w.ConfineWithChildEnv(cmd, workingDir, childEnv)
	}
	return w.ConfineTrustedInfraWithChildEnv(cmd, workingDir, childEnv)
}

// floorChildEnv is the delta that turns the launcher's environment into the
// environment the floor gives a server configured with cfg.Env: every name the
// floored merge assigns differently from the floored base, plus every name the
// merge REMOVES and the base still carries.
//
// The comparison is by NAME over both environments rather than over cfg.Env's
// keys, because the floor does not merely pass names through. It derives some
// from the environment it judges — a configured npm_config_userconfig moves
// npm's effective cache, so the floor's npm_config_cache redirect lands at a
// different scratch path — and those derived names are exactly the ones a
// cfg.Env-keyed overlay dropped. A name whose floored value equals the
// launcher's is not in the delta: the launcher already carries it, and bwrap
// starts the child from the launcher's environment.
func floorChildEnv(launcherEnv, flooredMerged []string) sandbox.ChildEnvDelta {
	base, merged := envMap(launcherEnv), envMap(flooredMerged)
	delta := sandbox.ChildEnvDelta{Set: map[string]string{}}
	for name, value := range merged {
		if b, present := base[name]; !present || b != value {
			delta.Set[name] = value
		}
	}
	for name := range base {
		if _, present := merged[name]; !present {
			delta.Unset = append(delta.Unset, name)
		}
	}
	return delta
}

// envMap indexes env by name, last occurrence wins, matching exec.
func envMap(env []string) map[string]string {
	out := make(map[string]string, len(env))
	for _, entry := range env {
		if name, value, ok := strings.Cut(entry, "="); ok {
			out[name] = value
		}
	}
	return out
}

// hasRegisterableToolsLocked reports whether c has discovered tools eligible
// for RegisterTools. Callers must hold c.mu.
func (c *conn) hasRegisterableToolsLocked() bool {
	if c.closed {
		return false
	}
	return c.status == "connected" ||
		(c.status != "failed" && len(c.tools) > 0 && (c.status == "needs_auth" || c.latched))
}

// hasCallableToolsLocked reports whether c has discovered tools that should be
// advertised by ToolDefinitions. Callers must hold c.mu.
func (c *conn) hasCallableToolsLocked() bool {
	return !c.pendingRegister && c.hasRegisterableToolsLocked()
}

// ToolDefinitions returns namespaced tool definitions from servers whose
// tools are registered and callable: connected servers, plus servers whose
// registered tools survive a later needs_auth or latched refusal. A server
// demoted to "failed" during RegisterTools contributes no definitions, and a
// connect-stage failure contributes none because it has no discovered tools.
// Each conn's state is read under its mutex: RetryFailed can publish a new
// session and a new tool list for a conn after a failed first connect.
func (m *Manager) ToolDefinitions() []llm.ToolDefinition {
	if m == nil {
		return nil
	}
	var defs []llm.ToolDefinition
	for i := range m.conns {
		c := &m.conns[i]
		c.mu.Lock()
		if c.hasCallableToolsLocked() {
			defs = append(defs, c.tools...)
		}
		c.mu.Unlock()
	}
	return defs
}

// RegisterTools registers execution closures for all MCP tools from
// connected servers into the given tool.Registry. It does not abort the
// whole batch when one server's tools fail name validation or collide with
// an existing registration: that server is demoted to status "failed" and
// reported in the returned []ServerOutcome with Stage "register", and the
// next server is attempted. Only the namespaced names THAT SERVER itself
// successfully registered before the failure are rolled back — a name that
// already belongs to an earlier winner (or a built-in tool) is never
// touched, because it was never added to the failing server's own list.
func (m *Manager) RegisterTools(reg *tool.Registry) []ServerOutcome {
	if m == nil {
		return nil
	}
	var outcomes []ServerOutcome
	for i := range m.conns {
		c := &m.conns[i]
		c.mu.Lock()
		registerable := c.hasRegisterableToolsLocked()
		c.mu.Unlock()
		if !registerable {
			continue
		}
		if _, outcome := m.registerConn(c, reg); outcome != nil {
			outcomes = append(outcomes, *outcome)
		}
	}
	return outcomes
}

// registerConn registers c's tools into reg through execution closures that
// dispatch against c's CURRENT session. A tool that fails name validation,
// collides, or cannot register demotes c to "failed" and is reported; only the
// names c itself added before that failure are rolled back (see failRegister).
// Registration always runs on the session's own turn driver — at init, or from
// RetryFailed before a turn's first round — so the collision check sees every
// name an earlier server already claimed; the registry itself self-synchronizes.
func (m *Manager) registerConn(c *conn, reg *tool.Registry) (bool, *ServerOutcome) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return false, nil
	}
	tools := c.tools
	origNames := c.origNames
	c.mu.Unlock()
	var added []string
	for _, td := range tools {
		// Validate the namespaced name (length, charset).
		if err := llm.ValidateToolName(td.Name); err != nil {
			outcome := failRegister(c, reg, added, fmt.Errorf("MCP tool %q: %w", td.Name, err))
			return false, &outcome
		}

		// Check for collision with existing tools (built-ins, or another
		// server's tools).
		if reg.Get(td.Name) != nil {
			outcome := failRegister(c, reg, added, fmt.Errorf("MCP tool %q collides with existing tool", td.Name))
			return false, &outcome
		}

		// Look up the original MCP tool name for CallTool.
		origName := origNames[td.Name]

		if err := reg.Register(tool.RegisteredTool{
			Definition: td,
			Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
				call := func(sess *mcpsdk.ClientSession) (*mcpsdk.CallToolResult, error) {
					if sess == nil {
						return nil, mcpsdk.ErrConnectionClosed
					}
					return sess.CallTool(ctx, &mcpsdk.CallToolParams{
						Name:      origName,
						Arguments: args,
					})
				}

				// Read the CURRENT session and decide whether an auth-driven
				// replacement must happen before this call; a cached
				// needs_auth error with an unchanged fingerprint returns here
				// without touching the (possibly latched) session.
				session, err := m.prepareCallSession(ctx, c)
				if err != nil {
					return nil, err
				}
				result, err := call(session)
				if err != nil {
					if primary, combined := extractAuthErrors(err); combined != nil {
						c.recordCallAuthError(session, err, primary, combined)
						return nil, combined
					}
					if c.isCurrentSession(session) {
						if cached := c.cachedAuthError(); cached != nil {
							return nil, cached
						}
						if authErr := c.latchedAuthError(); authErr != nil {
							return nil, authErr
						}
					}
					if isDroppedConn(err) && c.isCurrentSession(session) {
						// Channel A: the transport itself dropped — the SDK's
						// ErrConnectionClosed, or the raw transport error a call
						// racing the teardown surfaces first (see isDroppedConn);
						// never a ctx cancellation, never a plain JSON-RPC error,
						// and never a typed auth refusal.
						// Demote the conn and, if reconnect actually swaps in a
						// healed session, retry this same call once against it.
						if blocked, authErr := c.markDegraded(session, err); blocked {
							if authErr != nil {
								return nil, authErr
							}
							return nil, err
						}
						if newSess, ok := c.reconnect(ctx); ok {
							if m.OnReconnect != nil {
								m.OnReconnect(c.name)
							}
							session = newSess
							result, err = call(newSess)
						}
					}
				}

				if err != nil {
					if primary, combined := extractAuthErrors(err); combined != nil {
						c.recordCallAuthError(session, err, primary, combined)
						return nil, combined
					}
					// A reconnect attempt that ended in an auth refusal caches
					// that typed error; return it instead of the dropped-conn
					// error that triggered the redial.
					if c.isCurrentSession(session) {
						if cached := c.cachedAuthError(); cached != nil {
							return nil, cached
						}
						if authErr := c.latchedAuthError(); authErr != nil {
							return nil, authErr
						}
					} else if isDroppedConn(err) {
						if cached := c.cachedAuthErrorIfCleared(); cached != nil {
							return nil, cached
						}
					}
					// Final Channel-A error return: a ctx cancellation, a plain
					// JSON-RPC error, or an ErrConnectionClosed that reconnect
					// either didn't attempt or couldn't heal (in which case
					// markDegraded already stamped lastErr above; recording it
					// again here is harmless — it doesn't touch status).
					if authErr := c.recordError(session, err); authErr != nil {
						return nil, authErr
					}
					return nil, err
				}
				c.recordSuccess(session)
				body := mcpResultToString(result)
				var structured any
				if result != nil {
					structured = result.StructuredContent
				}
				if result != nil && result.IsError {
					// Channel B: the server reported a tool-level error (e.g. an
					// upstream 4xx). Return it through the error path so the tool
					// result reaches the model as an error-typed tool_result and
					// renders red, instead of a green success carrying the error text.
					//
					// Record the actual body text as lastErr — NOT the sentinel
					// error returned below — so Servers() surfaces the real
					// upstream message (e.g. "upstream 400") rather than the
					// generic sentinel, which carries no diagnostic detail. status
					// stays whatever it already was (typically "connected"): the
					// server is reachable and responding, just reporting an
					// application-level error for this call.
					_ = c.recordError(session, errors.New(body))
					return tool.StructuredResult{
						Output: body,
						Value:  structured,
					}, errors.New("MCP tool reported an error")
				}
				return tool.StructuredResult{
					Output: body,
					Value:  structured,
				}, nil
			},
		}); err != nil {
			outcome := failRegister(c, reg, added, fmt.Errorf("registering MCP tool %q: %w", td.Name, err))
			return false, &outcome
		}

		added = append(added, td.Name)
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		for _, n := range added {
			reg.Remove(n)
		}
		return false, nil
	}
	c.pendingRegister = false
	if len(added) > 0 {
		c.toolsRegistered = true
	}
	c.mu.Unlock()
	return true, nil
}

// failRegister rolls back exactly the names c itself added to reg (added)
// before hitting err, demotes c to status "failed", and returns the
// ServerOutcome to report. It must never be passed a name that belongs to a
// different conn: added tracks only names the CALLER appended after its own
// successful reg.Register calls, so a collision with an earlier winner's
// name — which never entered this conn's added list — leaves that name alone.
func failRegister(c *conn, reg *tool.Registry, added []string, err error) ServerOutcome {
	for _, n := range added {
		reg.Remove(n)
	}
	c.mu.Lock()
	oldSess := c.session
	oldCancel := c.lifeCancel
	oldObs := c.authObserver
	c.session = nil
	c.lifeCancel = nil
	c.authObserver = nil
	c.status = "failed"
	c.connectFailed = false
	c.toolsRegistered = false
	c.pendingRegister = false
	c.authErr = nil
	c.authFingerprint = ""
	c.latched = false
	c.needsReplacement = false
	c.failedReplacement = false
	c.failedReplacementFP = ""
	c.lastErr = err
	c.lastErrAt = c.clock()
	c.mu.Unlock()
	oldObs.fenceTeardown()
	if oldCancel != nil {
		oldCancel()
	}
	if oldSess != nil {
		_ = oldSess.Close()
	}
	return ServerOutcome{Name: c.name, Stage: "register", Err: err}
}

// ServerRecovery reports a server that connected on a retry after its first
// connect failed, with the tools that attempt registered into the caller's
// registry. Tools are the namespaced names now callable.
type ServerRecovery struct {
	Name  string
	Tools []string
}

// RetryFailed dials every server whose first connect failed and has not
// connected since, and registers the tools of each one that now answers.
//
// This is the only path that can heal a server whose initial connect failed:
// the lazy reconnect in a registered tool's closure cannot run for a server
// that registered no tools. The caller runs it on its own turn's path, so the
// batch's total dial cost is ONE reconnectDialTimeout, not one per server: every
// eligible conn dials concurrently. That is also what keeps the retry
// converging — a serial batch long enough to outlast reconnectBackoff would find
// the earlier servers' windows already elapsed and pay the whole batch again on
// the next call. ctx ending stops the batch before further dials start. A conn
// that closed in the meantime is skipped, and its freshly-connected session is
// discarded.
//
// A failed attempt sets the same reconnectBackoff window a failed lazy reconnect
// does, so a caller that retries once per turn does not pay a dial timeout on
// every turn against a server that is still down. An attempt cut short by ctx
// ending is not a failed attempt and sets no window: the server was never shown
// to be down.
//
// Registration reuses registerConn, so a recovered server's tools obey the same
// collision rule as at init: a name another server (or a built-in) already owns
// fails that server's registration and is reported rather than replacing the
// existing tool. Registration therefore stays serial, in config order, and only
// the dialing parallelizes. The manager knows no tool-name policy: a caller that
// applied one at startup applies it to ServerRecovery.Tools, whose names are
// already registered by the time this returns.
func (m *Manager) RetryFailed(ctx context.Context, reg *tool.Registry) ([]ServerRecovery, []ServerOutcome) {
	if m == nil {
		return nil, nil
	}
	// Dial phase. Each goroutine writes its own index and wg.Wait establishes
	// happens-before, so these slices need no mutex (the same shape NewManager
	// uses for conns).
	attempted := make([]bool, len(m.conns))
	needsRegister := make([]bool, len(m.conns))
	errs := make([]error, len(m.conns))
	var wg sync.WaitGroup
	for i := range m.conns {
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			attempted[i], needsRegister[i], errs[i] = m.connectIfRetryable(ctx, &m.conns[i])
		}(i)
	}
	wg.Wait()

	// Register phase: serial and in config order, because registerConn enforces
	// the collision rule against the shared registry.
	var recovered []ServerRecovery
	var outcomes []ServerOutcome
	for i := range m.conns {
		if !attempted[i] {
			continue
		}
		c := &m.conns[i]
		c.mu.Lock()
		closed := c.closed
		c.mu.Unlock()
		if closed {
			continue
		}
		if err := errs[i]; err != nil {
			outcomes = append(outcomes, ServerOutcome{Name: c.name, Stage: "connect", Err: err})
			continue
		}
		if !needsRegister[i] {
			continue
		}
		registered, outcome := m.registerConn(c, reg)
		if outcome != nil {
			outcomes = append(outcomes, *outcome)
			continue
		}
		if !registered {
			continue
		}
		recovered = append(recovered, ServerRecovery{Name: c.name, Tools: c.toolNames()})
	}
	return recovered, outcomes
}

// toolNames returns c's namespaced tool names.
func (c *conn) toolNames() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	names := make([]string, len(c.tools))
	for i, td := range c.tools {
		names[i] = td.Name
	}
	return names
}

// connectIfRetryable dials c with the manager's shared client when c is a conn
// whose first connect failed and that has not connected since, replacing it
// with the freshly-connected conn on success. attempted is false when c has
// nothing to retry — it connected, a retry is already in flight, it was closed,
// or its last failed attempt's backoff window has not elapsed. An auth failure
// whose credential/challenge fingerprint changed since that attempt bypasses
// the backoff window so signing in is picked up at the next round. A dial
// failure is recorded on c (so Servers() keeps naming the most recent cause),
// starts a backoff window, and is returned.
func (m *Manager) connectIfRetryable(ctx context.Context, c *conn) (attempted, needsRegister bool, err error) {
	c.mu.Lock()
	if c.closed || c.reconnecting {
		c.mu.Unlock()
		return false, false, nil
	}
	if !c.connectFailed {
		if c.status == "failed" {
			c.mu.Unlock()
			return false, false, nil
		}
		if c.status == "connected" && len(c.tools) > 0 && !c.toolsRegistered {
			c.mu.Unlock()
			return true, true, nil
		}
		if c.status != "needs_auth" && !c.latched {
			c.mu.Unlock()
			return false, false, nil
		}
		recordedFP := c.authFingerprint
		toolsRegistered := c.toolsRegistered
		needsReplacement := c.needsReplacement
		status := c.status
		c.mu.Unlock()
		currentFP := c.currentFingerprint()
		if currentFP == recordedFP && !needsReplacement && status == "needs_auth" {
			return false, false, nil
		}
		if toolsRegistered {
			if ctx.Err() != nil {
				return false, false, nil //nolint:nilerr // pre-canceled ctx skips starting a replacement attempt, matching RetryFailed's loop check
			}
			newSess, inFlight, attempted, replaceErr := c.replaceSession(ctx)
			if newSess != nil {
				return attempted, false, nil
			}
			if inFlight != nil {
				c.mu.Lock()
				onWait := c.onWaitReplacement
				c.mu.Unlock()
				_, waitErr := waitForJoinedFlight(ctx, c, inFlight, onWait)
				if waitErr == nil {
					return true, false, nil
				}
				c.mu.Lock()
				closed := c.closed
				c.mu.Unlock()
				if closed {
					return false, false, nil
				}
				return true, false, waitErr
			}
			if !attempted {
				return false, false, nil
			}
			c.mu.Lock()
			closed := c.closed
			c.mu.Unlock()
			if closed {
				return false, false, nil
			}
			return true, false, replaceErr
		}
	} else {
		c.mu.Unlock()
	}
	result := c.attemptReconnect(ctx, reconnectInitialRecovery, false, m.client)
	return result.attempted, result.needsRegister, result.err
}

// commit installs the client, the freshly-connected session, its lifetime
// context, and the tools discovered on it, unless c was closed while the dial
// was in flight — then the new session is closed instead of leaked, c stays
// failed, and commit reports false.
//
// The client is installed with the session because it is what a LATER reconnect
// needs: a conn built by failedConn has no client, so without this the lazy
// reconnect after a recovered connection drops would call Connect on a nil
// client.
func (c *conn) commit(client *mcpsdk.Client, connected *conn, fingerprint string) bool {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		connected.authObserver.fenceTeardown()
		if connected.lifeCancel != nil {
			connected.lifeCancel()
		}
		if connected.session != nil {
			_ = connected.session.Close()
		}
		return false
	}
	old := c.session
	oldCancel := c.lifeCancel
	oldObs := c.authObserver
	c.client = client
	c.session = connected.session
	c.tools = connected.tools
	c.origNames = connected.origNames
	c.lifeCancel = connected.lifeCancel
	c.authObserver = connected.authObserver
	c.status = "connected"
	c.connectFailed = false
	c.pendingRegister = !c.toolsRegistered && len(connected.tools) > 0
	c.lastErr = nil
	c.lastErrAt = time.Time{}
	c.backoffUntil = c.clock().Add(reconnectBackoff)
	c.authErr = nil
	c.authFingerprint = fingerprint
	c.latched = false
	c.needsReplacement = false
	c.failedReplacement = false
	c.failedReplacementFP = ""
	c.mu.Unlock()
	oldObs.fenceTeardown()
	if oldCancel != nil {
		oldCancel()
	}
	if old != nil {
		_ = old.Close()
	}
	c.attachAuthObserver(connected.authObserver)
	return true
}

// Servers returns per-server info including name, namespaced tool names,
// live status, and the last error of any kind (including a Channel-B
// application error that does not change status). It reads each conn's live
// state under its mutex rather than a construction-time snapshot, so a
// status or error change from a concurrent Close(), reconnect swap (Task 8),
// or exec closure (Task 13) is always reflected.
func (m *Manager) Servers() []mcpconfig.ServerInfo {
	if m == nil {
		return nil
	}
	out := make([]mcpconfig.ServerInfo, len(m.conns))
	for i := range m.conns {
		c := &m.conns[i]
		c.mu.Lock()
		name := c.name
		status := c.status
		lastErr := c.lastErr
		tools := make([]string, len(c.tools))
		for j, td := range c.tools {
			tools[j] = td.Name
		}
		c.mu.Unlock()
		out[i] = mcpconfig.ServerInfo{Name: name, Tools: tools, Status: status, Error: errString(lastErr)}
	}
	return out
}

// errString returns err's message, or "" if err is nil — a nil-safe
// conversion so a healthy server (lastErr never set) reports Error=="".
func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// Close shuts down all MCP server connections. Each conn's mutex serializes
// Close with a future reconnect swap (Tasks 7-8): closed is set and the
// session reference cleared under the lock, then the session itself is
// closed outside the lock so a slow server shutdown cannot block other
// conns' Close or a concurrent Servers() call.
func (m *Manager) Close() {
	if m == nil {
		return
	}
	var flights []*reconnectFlight
	for i := range m.conns {
		c := &m.conns[i]
		c.mu.Lock()
		c.closed = true
		c.pendingRegister = false
		flight := c.flight
		sess := c.session
		c.session = nil
		cancel := c.lifeCancel
		c.lifeCancel = nil
		oldObs := c.authObserver
		c.authObserver = nil
		c.mu.Unlock()
		flight.abort()
		oldObs.fenceTeardown()
		if cancel != nil {
			cancel()
		}
		if sess != nil {
			_ = sess.Close()
		}
		if flight != nil {
			flights = append(flights, flight)
		}
	}
	for _, flight := range flights {
		<-flight.done
	}
	if m.auth != nil {
		waitCtx, cancel := context.WithTimeout(context.Background(), m.auth.RefreshDrainTimeout())
		_ = m.auth.WaitPendingRefreshes(waitCtx)
		cancel()
	}
}

// lockedSession returns c's current session under c.mu, so a concurrent
// reconnect swap or Close is never observed mid-update. The exec closure
// calls this on every invocation — rather than capturing session once, at
// RegisterTools time, the way it did before Task 8 — because a reconnect
// swap can now change session out from under a long-lived conn.
func (c *conn) lockedSession() *mcpsdk.ClientSession {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.session
}

func (c *conn) isCurrentSession(sess *mcpsdk.ClientSession) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.session == sess
}

// authFingerprint returns the credential/challenge store fingerprint for
// endpoint's canonical URL, or "" when no store is configured or the endpoint
// cannot be canonicalized.
func (m *Manager) authFingerprint(endpoint string) string {
	if m == nil || m.auth == nil || m.auth.Store == nil || endpoint == "" {
		return ""
	}
	canonical, err := mcpauth.CanonicalEndpoint(endpoint)
	if err != nil {
		return ""
	}
	fingerprint, err := m.auth.Store.CredentialFingerprint(canonical)
	if err != nil {
		return ""
	}
	return fingerprint
}

func (c *conn) currentFingerprint() string {
	if c.fingerprint == nil {
		return ""
	}
	return c.fingerprint()
}

// extractAuthErrors collects every *mcpauth.AuthError in err's unwrap tree in
// encounter order, returning the first as primary and either primary itself or
// errors.Join of all collected auth errors so joined storage failures survive
// alongside the primary typed refusal without leaking SDK wrapper errors.
func extractAuthErrors(err error) (*mcpauth.AuthError, error) {
	var found []*mcpauth.AuthError
	seen := make(map[*mcpauth.AuthError]bool)
	seenMsg := make(map[string]bool)
	var walk func(error)
	walk = func(e error) {
		if e == nil {
			return
		}
		if authErr, ok := e.(*mcpauth.AuthError); ok { //nolint:errorlint // intentionally inspects each direct node while walking the unwrap tree
			if seen[authErr] {
				return
			}
			seen[authErr] = true
			if msg := authErr.Error(); !seenMsg[msg] {
				seenMsg[msg] = true
				found = append(found, authErr)
			}
			walk(authErr.Err)
			return
		}
		switch unwrapped := e.(type) { //nolint:errorlint // intentionally dispatches single/multi Unwrap on the current node
		case interface{ Unwrap() []error }:
			for _, child := range unwrapped.Unwrap() {
				walk(child)
			}
		case interface{ Unwrap() error }:
			walk(unwrapped.Unwrap())
		}
	}
	walk(err)
	if len(found) == 0 {
		return nil, nil
	}
	if len(found) == 1 {
		return found[0], found[0]
	}
	joined := make([]error, len(found))
	for i, authErr := range found {
		joined[i] = authErr
	}
	return found[0], errors.Join(joined...)
}

type authRefusal struct {
	err error
}

// authRefusalObserver records typed auth refusals from background GET
// streams. The streamable HTTP SDK formats those errors with %v while failing
// the session, so this is the only point where the typed refusal survives.
type authRefusalObserver struct {
	mu            sync.Mutex
	pending       []authRefusal
	onRefusal     func(authRefusal)
	boundFP       string
	onFingerprint func(string)
	onFence       func()
}

func (o *authRefusalObserver) fenceTeardown() {
	if o != nil && o.onFence != nil {
		o.onFence()
	}
}

func (o *authRefusalObserver) observe(refusal authRefusal) {
	if o == nil || refusal.err == nil {
		return
	}
	o.mu.Lock()
	callback := o.onRefusal
	if callback == nil {
		o.pending = append(o.pending, refusal)
		o.mu.Unlock()
		return
	}
	o.mu.Unlock()
	callback(refusal)
}

func (o *authRefusalObserver) observeFingerprint(fp string) {
	if o == nil || fp == "" {
		return
	}
	o.mu.Lock()
	o.boundFP = fp
	callback := o.onFingerprint
	o.mu.Unlock()
	if callback != nil {
		callback(fp)
	}
}

func (o *authRefusalObserver) latestFingerprint() string {
	if o == nil {
		return ""
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.boundFP
}

func (o *authRefusalObserver) attach(onRefusal func(authRefusal), onFingerprint func(string)) {
	if o == nil {
		return
	}
	o.mu.Lock()
	o.onRefusal = onRefusal
	o.onFingerprint = onFingerprint
	pending := o.pending
	o.pending = nil
	fp := o.boundFP
	o.mu.Unlock()
	if fp != "" && onFingerprint != nil {
		onFingerprint(fp)
	}
	for _, refusal := range pending {
		onRefusal(refusal)
	}
}

func (o *authRefusalObserver) takePending() *authRefusal {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.pending) == 0 {
		return nil
	}
	refusal := o.pending[0]
	o.pending = o.pending[1:]
	return &refusal
}

// instrumentAuthRefusal wraps an http/sse SDK transport with an HTTP client
// whose round tripper observes typed auth refusals on GET stream requests.
func instrumentAuthRefusal(transport mcpsdk.Transport) (mcpsdk.Transport, *authRefusalObserver) {
	observer := &authRefusalObserver{}
	wrapped := mcphttp.ObserveTransportAuth(transport, func(err error) {
		if err == nil {
			return
		}
		if primary, combined := extractAuthErrors(err); combined != nil {
			if primary.Kind == mcpauth.ErrKindTransient {
				return
			}
			observer.observe(authRefusal{err: combined})
			return
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			observer.observe(authRefusal{err: err})
		}
	}, observer.observeFingerprint)
	observer.onFence = func() { mcphttp.FenceTransportTeardown(wrapped) }
	return wrapped, observer
}

// observedAuthError upgrades an untyped SDK failure to the typed auth refusal
// observed on a background stream request, when one was recorded.
func observedAuthError(err error, observer *authRefusalObserver) error {
	if err == nil || observer == nil {
		return err
	}
	if _, ok := errors.AsType[*mcpauth.AuthError](err); ok {
		return err
	}
	if refusal := observer.takePending(); refusal != nil && refusal.err != nil {
		return refusal.err
	}
	return err
}

func (c *conn) attachAuthObserver(observer *authRefusalObserver) {
	if observer == nil {
		return
	}
	observer.attach(
		func(refusal authRefusal) {
			c.recordBackgroundAuthRefusal(observer, refusal)
		},
		func(fp string) {
			c.updateBoundFingerprint(observer, fp)
		},
	)
}

func (c *conn) updateBoundFingerprint(observer *authRefusalObserver, fp string) {
	if fp == "" {
		return
	}
	c.mu.Lock()
	if !c.closed && c.status != "failed" && c.authObserver == observer {
		c.authFingerprint = fp
	}
	c.mu.Unlock()
}

// recordBackgroundAuthRefusal applies an auth refusal observed on a background
// GET stream. Such a refusal fails the SDK session terminally: 403
// insufficient_scope must replace the session before the next call, while
// other refusals cache the typed needs_auth error for the next call.
func (c *conn) recordBackgroundAuthRefusal(observer *authRefusalObserver, refusal authRefusal) {
	if refusal.err == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.status == "failed" || c.authObserver != observer {
		return
	}
	observer.fenceTeardown()
	if primary, combined := extractAuthErrors(refusal.err); combined != nil {
		switch primary.Kind {
		case mcpauth.ErrKindInsufficientScope:
			c.lastErr = combined
			c.lastErrAt = c.clock()
			c.latched = true
			c.needsReplacement = true
			c.authObserver = nil
		case mcpauth.ErrKindNeedsAuth, mcpauth.ErrKindReauthRequired, mcpauth.ErrKindClientRequired:
			c.status = "needs_auth"
			c.authErr = primary
			c.latched = true
			c.needsReplacement = false
			c.lastErr = combined
			c.lastErrAt = c.clock()
			c.authObserver = nil
		default:
			c.status = "degraded"
			c.lastErr = combined
			c.lastErrAt = c.clock()
			c.latched = true
			c.needsReplacement = true
			c.authObserver = nil
		}
		return
	}
	c.status = "degraded"
	c.lastErr = refusal.err
	c.lastErrAt = c.clock()
	c.latched = true
	c.needsReplacement = true
	c.authObserver = nil
}

func (c *conn) latchedAuthError() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.latched || !c.needsReplacement {
		return nil
	}
	if _, ok := errors.AsType[*mcpauth.AuthError](c.lastErr); ok {
		return c.lastErr
	}
	return nil
}

func (c *conn) cachedAuthError() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cachedAuthErrorLocked()
}

func (c *conn) cachedAuthErrorIfCleared() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.session != nil {
		return nil
	}
	return c.cachedAuthErrorLocked()
}

func (c *conn) cachedAuthErrorLocked() error {
	if c.status == "needs_auth" && c.authErr != nil {
		if typed, ok := errors.AsType[*mcpauth.AuthError](c.lastErr); ok && typed == c.authErr {
			return c.lastErr
		}
		return c.authErr
	}
	return nil
}

func (c *conn) activeAuthRefusalLocked() error {
	if cached := c.cachedAuthErrorLocked(); cached != nil {
		return cached
	}
	if c.latched || c.needsReplacement {
		if _, ok := errors.AsType[*mcpauth.AuthError](c.lastErr); ok {
			return c.lastErr
		}
		if c.authErr != nil {
			return c.authErr
		}
	}
	return nil
}

// terminalAuthSessionFailure reports whether rawErr shows the SDK session
// itself was left unusable (transport drop or missing session), rather than a
// non-terminal rejected request.
func terminalAuthSessionFailure(rawErr error) bool {
	if rawErr == nil {
		return false
	}
	return isDroppedConn(rawErr) || errors.Is(rawErr, mcpsdk.ErrSessionMissing)
}

// recordCallAuthError records a typed auth refusal observed by a tool call.
// A 403 insufficient-scope refusal fails only this call and records the
// post-challenge fingerprint so unchanged credentials reuse a healthy HTTP
// session without a spurious redial. When the transport latched (legacy SSE)
// or the SDK session failed terminally, the next call replaces the session
// even with the same token. Other refusals mark the connection needs_auth and
// preserve tools.
func (c *conn) recordCallAuthError(sess *mcpsdk.ClientSession, rawErr error, authErr *mcpauth.AuthError, combined error) {
	if combined == nil {
		combined = authErr
	}
	switch authErr.Kind {
	case mcpauth.ErrKindInsufficientScope:
		latched := c.cfg.Type == "sse" || terminalAuthSessionFailure(rawErr)
		c.mu.Lock()
		if c.session == sess {
			c.lastErr = combined
			c.lastErrAt = c.clock()
			if latched {
				c.latched = true
				c.needsReplacement = true
			}
		}
		c.mu.Unlock()
	case mcpauth.ErrKindNeedsAuth, mcpauth.ErrKindReauthRequired, mcpauth.ErrKindClientRequired:
		latched := c.cfg.Type == "sse" || terminalAuthSessionFailure(rawErr)
		c.mu.Lock()
		if c.session == sess {
			c.status = "needs_auth"
			c.authErr = authErr
			c.latched = latched
			c.needsReplacement = false
			c.lastErr = combined
			c.lastErrAt = c.clock()
		}
		c.mu.Unlock()
	case mcpauth.ErrKindConfiguration:
		var oldObs *authRefusalObserver
		c.mu.Lock()
		if c.session == sess {
			oldObs = c.authObserver
			c.status = "degraded"
			c.authErr = nil
			c.latched = true
			c.needsReplacement = true
			c.lastErr = combined
			c.lastErrAt = c.clock()
			c.authObserver = nil
		}
		c.mu.Unlock()
		oldObs.fenceTeardown()
	default:
		_ = c.recordError(sess, combined)
	}
}

// recordSuccess clears needs_auth/latched state and the last error after a
// successful call, restoring the connection to "connected".
func (c *conn) recordSuccess(sess *mcpsdk.ClientSession) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.session != sess {
		return
	}
	if c.latched || c.needsReplacement || c.authErr != nil || c.status == "needs_auth" {
		// A background auth refusal arrived while the call was in flight;
		// keep the refusal state for the next call's replacement/cached path.
		return
	}
	c.status = "connected"
	c.authErr = nil
	c.latched = false
	c.needsReplacement = false
	c.lastErr = nil
	c.lastErrAt = time.Time{}
}

// prepareCallSession returns the session a tool call should use. A needs_auth
// connection with the same credential fingerprint returns its cached typed
// error without touching the session; a changed fingerprint or a latched
// insufficient-scope session is replaced before the call, bypassing the
// ordinary reconnect backoff.
func (m *Manager) prepareCallSession(ctx context.Context, c *conn) (*mcpsdk.ClientSession, error) {
	for {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return nil, mcpsdk.ErrConnectionClosed
		}
		if c.reconnecting && c.flight != nil {
			flight := c.flight
			onWait := c.onWaitReplacement
			if flight.tryJoin() {
				c.mu.Unlock()
				return waitForJoinedFlight(ctx, c, flight, onWait)
			}
			c.mu.Unlock()
			select {
			case <-flight.done:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		status := c.status
		cachedErr := c.cachedAuthErrorLocked()
		fingerprint := c.authFingerprint
		latched := c.latched
		needsReplacement := c.needsReplacement
		hasFingerprint := c.fingerprint != nil
		c.mu.Unlock()

		if status != "needs_auth" && !latched && !needsReplacement {
			if status == "failed" {
				return nil, mcpsdk.ErrConnectionClosed
			}
			if !hasFingerprint || c.currentFingerprint() == fingerprint {
				session := c.lockedSession()
				if session == nil {
					return nil, mcpsdk.ErrConnectionClosed
				}
				return session, nil
			}
		} else if status == "needs_auth" && !needsReplacement && cachedErr != nil {
			if c.currentFingerprint() == fingerprint {
				return nil, cachedErr
			}
		}
		newSess, inFlight, attempted, replaceErr := c.replaceSession(ctx)
		if newSess != nil {
			return newSess, nil
		}
		if inFlight != nil {
			c.mu.Lock()
			onWait := c.onWaitReplacement
			c.mu.Unlock()
			return waitForJoinedFlight(ctx, c, inFlight, onWait)
		}
		if replaceErr != nil && (errors.Is(replaceErr, context.Canceled) || errors.Is(replaceErr, context.DeadlineExceeded)) {
			return nil, replaceErr
		}
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return nil, mcpsdk.ErrConnectionClosed
		}
		if !attempted {
			if c.reconnecting && c.flight != nil {
				c.mu.Unlock()
				continue
			}
			if c.status != "needs_auth" && c.status != "failed" && !c.latched && !c.needsReplacement && c.session != nil {
				fingerprint := c.authFingerprint
				hasFingerprint := c.fingerprint != nil
				c.mu.Unlock()
				if !hasFingerprint || c.currentFingerprint() == fingerprint {
					continue
				}
				c.mu.Lock()
				if c.closed {
					c.mu.Unlock()
					return nil, mcpsdk.ErrConnectionClosed
				}
			}
		}
		cachedAuthErr := c.authErr
		lastErr := c.lastErr
		c.mu.Unlock()
		if attempted && replaceErr != nil {
			return nil, replaceErr
		}
		if typed, ok := errors.AsType[*mcpauth.AuthError](lastErr); ok && typed == cachedAuthErr {
			return nil, lastErr
		}
		if lastErr != nil {
			return nil, lastErr
		}
		if cachedAuthErr != nil {
			return nil, cachedAuthErr
		}
		return nil, mcpsdk.ErrConnectionClosed
	}
}

func waitForJoinedFlight(ctx context.Context, c *conn, flight *reconnectFlight, onWait func()) (*mcpsdk.ClientSession, error) {
	if onWait != nil {
		onWait()
	}
	select {
	case <-flight.done:
		flight.leave(false)
	case <-ctx.Done():
		if flight.leave(true) {
			<-flight.done
		}
		return nil, ctx.Err()
	}
	if flight.ok {
		if sess := c.lockedSession(); sess != nil {
			return sess, nil
		}
		return nil, mcpsdk.ErrConnectionClosed
	}
	if flight.err != nil {
		return nil, flight.err
	}
	return nil, mcpsdk.ErrConnectionClosed
}

// isDroppedConn reports whether err means the transport itself dropped and a
// lazy reconnect should be attempted. The SDK normally surfaces a dropped
// session as mcpsdk.ErrConnectionClosed, but a call that races the transport
// teardown can surface the underlying transport error first — before the SDK
// marks the session closed and wraps it. The two ends of the transport fail
// differently: the WRITE side yields io.ErrClosedPipe (in-memory/stdio pipe),
// os.ErrClosed (a real subprocess pipe), or net.ErrClosed (an sse/http
// socket); the READ side yields io.EOF (the stream ended cleanly after the
// peer hung up) or io.ErrUnexpectedEOF (it ended mid-message). All of them
// mean the same thing — the peer is gone, so redial. A live CallTool never
// returns EOF, so an EOF here is unambiguously a drop. A ctx cancellation or a
// plain JSON-RPC application error is none of these, so it is not treated as a
// drop (see the discrimination cases in cov_reconnect_test.go — a handler's
// application error comes back as a result with IsError set, with a nil call
// error, so it never reaches this predicate at all).
func isDroppedConn(err error) bool {
	// A ctx cancellation is never a drop, even when the SDK joins it with an
	// underlying transport error: the mcp transport's cancellation path returns
	// errors.Join(ctx.Err(), ...), so that join can carry an io.EOF the checks
	// below would otherwise match. Excluding it first keeps a cancelled call
	// from being reclassified as a drop.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	return errors.Is(err, mcpsdk.ErrConnectionClosed) ||
		errors.Is(err, io.ErrClosedPipe) ||
		errors.Is(err, os.ErrClosed) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF)
}

// markDegraded records a dropped connection (see isDroppedConn) on c, demoting
// its status to "degraded". It does not touch session, dial, or
// backoffUntil: a subsequent call to reconnect (gated by backoffUntil)
// decides whether THIS call may trigger a redial. When a background or
// concurrent auth refusal has already latched the connection or marked it
// needs_auth, markDegraded preserves that state and returns the refusal with
// blocked=true so the caller does not overwrite status or trigger an ordinary
// reconnect.
func (c *conn) markDegraded(sess *mcpsdk.ClientSession, err error) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if sess != nil && c.session != sess {
		return false, nil
	}
	if c.latched || c.needsReplacement || c.authErr != nil || c.status == "needs_auth" {
		return true, c.activeAuthRefusalLocked()
	}
	c.status = "degraded"
	c.lastErr = err
	c.lastErrAt = time.Now()
	return false, nil
}

// recordError records the last error observed on c — a Channel-A transport
// error or a Channel-B application error (the server itself reported a tool
// result as an error) — WITHOUT changing status. Unlike markDegraded, a
// Channel-B failure means the server is reachable and responding; it is only
// this call's result that failed, so status must stay whatever it already
// was (typically "connected"). Calling recordError after markDegraded already
// ran for the same failed call is harmless: it just overwrites lastErr with
// the same (or, after a failed retry, a newer) error. When a concurrent auth
// refusal has already latched the connection or marked it needs_auth,
// recordError preserves that typed refusal and returns it.
func (c *conn) recordError(sess *mcpsdk.ClientSession, err error) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if sess != nil && c.session != sess {
		return nil
	}
	if c.latched || c.needsReplacement || c.authErr != nil || c.status == "needs_auth" {
		return c.activeAuthRefusalLocked()
	}
	c.lastErr = err
	c.lastErrAt = time.Now()
	return nil
}

const (
	// connectSetupTimeout bounds transport setup, connect/initialize, and
	// tools/list. The connection owns a lifetime context that stays live after
	// a successful setup; the deadline cancels it only while setup is running.
	connectSetupTimeout = 10 * time.Second
	// reconnectDialTimeout bounds a lazy reconnect's redial (see reconnect),
	// independent of the triggering call's own context — see reconnect's doc
	// comment for why.
	reconnectDialTimeout = 10 * time.Second
	// reconnectBackoff is how long a conn waits before the NEXT lazy
	// reconnect attempt, whether the attempt that set it succeeded or
	// failed. On success, it stops a burst of calls against a
	// freshly-reconnected server from redialing needlessly. On failure, it
	// stops a burst of calls against a still-dead server from each
	// re-paying the full dial timeout.
	reconnectBackoff = 30 * time.Second
)

// mcpCleanupRequestTimeout bounds streamable DELETE cleanup requests made
// through the shared transport wrapper. Tests shrink it to observe the bound
// without waiting out the production timeout.
var mcpCleanupRequestTimeout = 5 * time.Second

// serverRequestTimeout imposes finite deadlines on cleanup requests without
// imposing a total timeout on healthy streaming GET responses.
func serverRequestTimeout(request *http.Request) time.Duration {
	if request != nil && request.Method == http.MethodDelete {
		return mcpCleanupRequestTimeout
	}
	return 0
}

// reconnect attempts to heal c after one of its calls reported
// mcpsdk.ErrConnectionClosed. It bails out immediately, without dialing, if c
// is already closed, a reconnect is already in flight for c (reconnecting),
// or a previous reconnect attempt's backoff window hasn't elapsed yet —
// backoffUntil's zero value means "try immediately", which is what every conn
// starts with. reconnecting is set under c.mu before the lock is released
// for the dial, so a second concurrent caller sees it immediately upon
// acquiring the lock, before doing any dialing of its own — see the field's
// own doc comment for why this matters.
//
// The dial itself is bounded by its own reconnectDialTimeout, derived from
// context.Background() rather than from ctx: a reconnect heals the conn for
// every future caller, not just the one whose call happened to hit the drop,
// so it deliberately does not inherit one triggering call's deadline or
// cancellation — the discrimination tests establish that ctx expiry and a
// dropped connection are independent signals in the first place, so there is
// no correctness reason to couple them. ctx is accepted only because the exec
// closure naturally has one to hand; it is otherwise unused here. (Flagged
// for review: this is a judgment call, not something the plan spelled out.)
//
// c.mu is released for the dial (which can take up to reconnectDialTimeout)
// so a concurrent Close() is never blocked behind a slow or hung server, then
// re-acquired (via swap) to commit or discard the result. A dial that
// completes after Close() has already run is discarded: its
// freshly-connected session is closed immediately and reconnect reports
// failure, exactly as if the dial had never happened — see swap.
//
// On success, reconnect returns the new session and true; the exec closure
// retries the triggering call once against it. On any failure (bailed out,
// dial/Connect error, or Close() won the race), it returns (nil, false) and
// the exec closure surfaces the original triggering error.
func (c *conn) reconnect(_ context.Context) (*mcpsdk.ClientSession, bool) {
	sess := c.attemptReconnect(context.Background(), reconnectLazy, false, nil).session
	return sess, sess != nil
}

func (c *conn) canBypassReplacementBackoffLocked(currentFP string) bool {
	if c.fingerprint != nil && currentFP != c.authFingerprint {
		return !c.failedReplacement || currentFP != c.failedReplacementFP
	}
	return c.needsReplacement && !c.failedReplacement
}

// replaceSession dials and initializes a replacement session for an
// auth-failed or latched connection before the next call. Backoff is bypassed
// only for the first replacement attempt for a given credential fingerprint or
// latch; subsequent attempts honor backoffUntil until it elapses or the
// credential fingerprint changes again.
func (c *conn) replaceSession(ctx context.Context) (*mcpsdk.ClientSession, *reconnectFlight, bool, error) {
	result := c.attemptReconnect(ctx, reconnectAuthReplacement, true, nil)
	return result.session, result.inFlight, result.attempted, result.err
}

type reconnectMode int

const (
	// reconnectLazy heals an ordinary dropped connection for an already
	// registered server.
	reconnectLazy reconnectMode = iota
	// reconnectAuthReplacement replaces an auth-failed or latched connection
	// before the next call.
	reconnectAuthReplacement
	// reconnectInitialRecovery dials a server whose first connect failed and
	// lists its tools so RetryFailed can register them.
	reconnectInitialRecovery
)

type reconnectResult struct {
	session       *mcpsdk.ClientSession
	inFlight      *reconnectFlight
	attempted     bool
	needsRegister bool
	err           error
}

func (c *conn) attemptReconnect(ctx context.Context, mode reconnectMode, joinExisting bool, managerClient *mcpsdk.Client) reconnectResult {
	if ctx == nil {
		ctx = context.Background()
	}
	authReplacement := mode == reconnectAuthReplacement
	initialRecovery := mode == reconnectInitialRecovery
	if !initialRecovery {
		if err := ctx.Err(); err != nil {
			return reconnectResult{err: err}
		}
	}
	var (
		flight       *reconnectFlight
		flightCtx    context.Context
		flightCancel context.CancelFunc
		dial         func(context.Context) (mcpsdk.Transport, error)
		client       *mcpsdk.Client
		cfg          mcpconfig.ServerConfig
	)
	for {
		var currentFP string
		if authReplacement {
			currentFP = c.currentFingerprint()
		}
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return reconnectResult{}
		}
		if c.reconnecting {
			inFlight := c.flight
			if !joinExisting || inFlight == nil {
				c.mu.Unlock()
				return reconnectResult{}
			}
			if inFlight.tryJoin() {
				c.mu.Unlock()
				return reconnectResult{inFlight: inFlight}
			}
			onWait := c.onWaitReplacement
			c.mu.Unlock()
			if onWait != nil {
				onWait()
			}
			select {
			case <-inFlight.done:
				continue
			case <-ctx.Done():
				return reconnectResult{err: ctx.Err()}
			}
		}
		bypassBackoff := false
		if authReplacement {
			if c.status == "failed" {
				c.mu.Unlock()
				return reconnectResult{}
			}
			if c.status == "connected" && !c.latched && !c.needsReplacement && c.session != nil &&
				(c.fingerprint == nil || currentFP == c.authFingerprint) {
				sess := c.session
				c.mu.Unlock()
				return reconnectResult{session: sess}
			}
			if c.status == "needs_auth" && !c.needsReplacement && c.cachedAuthErrorLocked() != nil &&
				(c.fingerprint == nil || currentFP == c.authFingerprint) {
				c.mu.Unlock()
				return reconnectResult{}
			}
			if c.status != "needs_auth" && c.status != "connected" && !c.latched && !c.needsReplacement && c.session != nil &&
				(c.fingerprint == nil || currentFP == c.authFingerprint) {
				c.mu.Unlock()
				return reconnectResult{}
			}
			bypassBackoff = c.canBypassReplacementBackoffLocked(currentFP)
		}
		if initialRecovery {
			if !c.connectFailed && (c.status == "failed" || (c.status != "needs_auth" && !c.latched)) {
				c.mu.Unlock()
				return reconnectResult{}
			}
			if c.clock().Before(c.backoffUntil) {
				if c.fingerprint == nil {
					c.mu.Unlock()
					return reconnectResult{}
				}
				fp := c.fingerprint
				c.mu.Unlock()
				currentFP = fp()
				c.mu.Lock()
				if c.closed || c.reconnecting || (!c.connectFailed && c.status != "needs_auth" && !c.latched) {
					c.mu.Unlock()
					return reconnectResult{}
				}
				if currentFP == c.authFingerprint && c.clock().Before(c.backoffUntil) {
					c.mu.Unlock()
					return reconnectResult{}
				}
			}
		} else if !bypassBackoff && c.clock().Before(c.backoffUntil) {
			c.mu.Unlock()
			return reconnectResult{}
		}
		flightCtx, flightCancel = context.WithCancel(context.Background())
		flight = newReconnectFlight(flightCancel)
		c.reconnecting = true
		c.flight = flight
		dial = c.dial
		client = c.client
		if initialRecovery && managerClient != nil {
			client = managerClient
		}
		cfg = c.cfg
		c.mu.Unlock()
		break
	}

	go func() {
		defer flightCancel()
		defer func() {
			c.mu.Lock()
			c.reconnecting = false
			if c.flight == flight {
				c.flight = nil
			}
			close(flight.done)
			c.mu.Unlock()
		}()

		preDialFP := c.currentFingerprint()
		dialCtx, cancel := context.WithTimeout(flightCtx, reconnectDialTimeout)
		defer cancel()

		if initialRecovery {
			connected := connectOneWithFingerprint(dialCtx, client, cfg, dial, preDialFP)
			if connected.status != "connected" {
				flight.err = connected.lastErr
				boundFP := connected.authFingerprint
				if boundFP == "" {
					boundFP = preDialFP
				}
				var (
					oldSess   *mcpsdk.ClientSession
					oldCancel context.CancelFunc
					oldObs    *authRefusalObserver
				)
				c.mu.Lock()
				// A cancellation is not evidence the server is down, so it neither
				// rewrites the recorded cause nor starts a backoff window.
				if !c.closed && flightCtx.Err() == nil {
					oldSess = c.session
					oldCancel = c.lifeCancel
					oldObs = c.authObserver
					c.session = nil
					c.lifeCancel = nil
					c.authObserver = nil
					c.status = connected.status
					c.lastErr = connected.lastErr
					c.lastErrAt = time.Now()
					c.backoffUntil = c.clock().Add(reconnectBackoff)
					c.latched = false
					c.needsReplacement = false
					c.authFingerprint = boundFP
					if connected.status == "needs_auth" {
						c.authErr = connected.authErr
					} else {
						c.authErr = nil
						if !c.toolsRegistered {
							c.connectFailed = true
						}
					}
				}
				c.mu.Unlock()
				oldObs.fenceTeardown()
				if oldCancel != nil {
					oldCancel()
				}
				if oldSess != nil {
					_ = oldSess.Close()
				}
				return
			}
			boundFP := connected.authFingerprint
			if boundFP == "" {
				boundFP = preDialFP
			}
			if !c.commit(client, &connected, boundFP) {
				flight.err = mcpsdk.ErrConnectionClosed
				return
			}
			flight.ok = true
			return
		}

		lifetime, lifeCancel, stopSetup := startConnectionLifetime(flightCtx)
		var observer *authRefusalObserver
		transport, err := dial(dialCtx)
		if err == nil {
			transport, observer = instrumentAuthRefusal(transport)
			var newSess *mcpsdk.ClientSession
			// The lazy redial builds a fresh confined command with its own private
			// child-env fd, so its parent copy is released exactly like the first
			// connect's.
			newSess, err = connectAndRelease(lifetime, client, transport)
			if err == nil {
				stopSetup()
				if lifetime.Err() != nil {
					err = observedAuthError(lifetime.Err(), observer)
					lifeCancel()
					_ = newSess.Close()
				} else if refusal := observer.takePending(); refusal != nil && refusal.err != nil {
					err = refusal.err
					lifeCancel()
					_ = newSess.Close()
				} else {
					boundFP := observer.latestFingerprint()
					if boundFP == "" {
						boundFP = preDialFP
					}
					old, committed := c.swap(newSess, connectionLifetime{cancel: lifeCancel, observer: observer, fingerprint: boundFP})
					if !committed {
						// Close() won the race while we were dialing: discard the
						// freshly-connected session rather than leak or publish it.
						observer.fenceTeardown()
						lifeCancel()
						_ = newSess.Close()
						flight.err = mcpsdk.ErrConnectionClosed
						return
					}
					c.attachAuthObserver(observer)
					if old != nil {
						_ = old.Close() // displaced session; closed outside the lock per swap's contract
					}
					flight.ok = true
					return
				}
			} else {
				err = observedAuthError(err, observer)
			}
		}
		stopSetup()
		lifeCancel()
		observer.fenceTeardown()

		// All callers canceling is not evidence the server is down, so it
		// neither stamps backoff nor clobbers connection state.
		if flightCtx.Err() != nil {
			if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				err = flightCtx.Err()
			}
			flight.err = err
			return
		}

		// The redial itself failed (dial or Connect error). Record the failure
		// and apply the same backoff as a success, so a burst of calls against a
		// still-dead server fails fast — returning the ORIGINAL triggering
		// error — instead of each re-paying a fresh dial timeout. The deferred
		// clear above handles reconnecting for this (and every other) exit path.
		var (
			oldSess   *mcpsdk.ClientSession
			oldCancel context.CancelFunc
			oldObs    *authRefusalObserver
		)
		if primary, combined := extractAuthErrors(err); combined != nil && primary.Kind.NeedsUserAuth() {
			flight.err = combined
			boundFP := observer.latestFingerprint()
			if boundFP == "" {
				boundFP = preDialFP
			}
			c.mu.Lock()
			if !c.closed {
				oldSess = c.session
				oldCancel = c.lifeCancel
				oldObs = c.authObserver
				c.session = nil
				c.lifeCancel = nil
				c.authObserver = nil
				c.status = "needs_auth"
				c.authErr = primary
				c.authFingerprint = boundFP
				c.latched = true
				c.needsReplacement = false
				c.failedReplacement = false
				c.failedReplacementFP = ""
				c.lastErr = combined
				c.lastErrAt = c.clock()
				c.backoffUntil = c.clock().Add(reconnectBackoff)
			}
			c.mu.Unlock()
			oldObs.fenceTeardown()
			if oldCancel != nil {
				oldCancel()
			}
			if oldSess != nil {
				_ = oldSess.Close()
			}
			return
		}
		if _, combined := extractAuthErrors(err); combined != nil {
			err = combined
		}
		flight.err = err
		c.mu.Lock()
		if !c.closed {
			if authReplacement {
				oldSess = c.session
				oldCancel = c.lifeCancel
				oldObs = c.authObserver
				c.session = nil
				c.lifeCancel = nil
				c.authObserver = nil
				c.status = "degraded"
				c.authErr = nil
				c.authFingerprint = preDialFP
				c.latched = true
				c.needsReplacement = true
				c.failedReplacement = true
				c.failedReplacementFP = preDialFP
			}
			c.lastErr = err
			c.lastErrAt = c.clock()
			c.backoffUntil = c.clock().Add(reconnectBackoff)
		}
		c.mu.Unlock()
		oldObs.fenceTeardown()
		if oldCancel != nil {
			oldCancel()
		}
		if oldSess != nil {
			_ = oldSess.Close()
		}
	}()

	if initialRecovery {
		select {
		case <-flight.done:
			flight.leave(false)
		case <-ctx.Done():
			if flight.leave(true) {
				<-flight.done
				if flight.ok {
					c.mu.Lock()
					closed := c.closed
					c.mu.Unlock()
					if closed {
						return reconnectResult{}
					}
					return reconnectResult{attempted: true, needsRegister: true}
				}
			}
			c.mu.Lock()
			closed := c.closed
			c.mu.Unlock()
			if closed {
				return reconnectResult{}
			}
			return reconnectResult{attempted: true, err: ctx.Err()}
		}
		c.mu.Lock()
		closed := c.closed
		c.mu.Unlock()
		if closed {
			return reconnectResult{}
		}
		if flight.ok {
			return reconnectResult{attempted: true, needsRegister: true}
		}
		return reconnectResult{attempted: true, err: flight.err}
	}

	sess, waitErr := waitForJoinedFlight(ctx, c, flight, nil)
	if waitErr != nil {
		return reconnectResult{attempted: true, err: waitErr}
	}
	return reconnectResult{session: sess, attempted: true}
}

type connectionLifetime struct {
	cancel      context.CancelFunc
	observer    *authRefusalObserver
	fingerprint string
}

// swap commits newSess as c's live session, unless c was closed while the
// (unlocked) dial that produced newSess was in flight. On success, it
// returns the displaced (old) session for the caller to Close() OUTSIDE any
// lock, and resets backoffUntil so the next reconnect attempt waits
// reconnectBackoff. On failure (c.closed is true), it returns (nil, false);
// newSess is then the caller's responsibility to discard. swap no longer
// touches reconnecting — reconnect's own deferred clear owns that for every
// exit path, including swap's. An optional lifetime replaces the connection's
// previous lifetime, whose cancel runs under the lock before returning.
func (c *conn) swap(newSess *mcpsdk.ClientSession, lifetimes ...connectionLifetime) (old *mcpsdk.ClientSession, committed bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, false
	}
	old = c.session
	if c.lifeCancel != nil {
		c.lifeCancel()
	}
	if c.authObserver != nil {
		c.authObserver.fenceTeardown()
	}
	c.session = newSess
	if len(lifetimes) > 0 {
		c.lifeCancel = lifetimes[0].cancel
		c.authObserver = lifetimes[0].observer
		c.authFingerprint = lifetimes[0].fingerprint
	} else if c.fingerprint != nil {
		c.authFingerprint = c.fingerprint()
	}
	c.status = "connected"
	c.connectFailed = false
	c.backoffUntil = c.clock().Add(reconnectBackoff)
	c.lastErr = nil
	c.lastErrAt = time.Time{}
	c.authErr = nil
	c.latched = false
	c.needsReplacement = false
	c.failedReplacement = false
	c.failedReplacementFP = ""
	return old, true
}

func sanitizeToolName(name string) string {
	return toolname.SanitizeMCPToolName(name)
}

// mcpSchemaToParams converts an MCP tool's InputSchema (any) to our
// map[string]any format used by llm.ToolDefinition.Parameters.
func mcpSchemaToParams(schema any) map[string]any {
	emptySchema := func() map[string]any {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	if schema == nil {
		return emptySchema()
	}
	// The MCP SDK returns InputSchema as a map[string]any from JSON unmarshaling.
	if m, ok := schema.(map[string]any); ok {
		return m
	}
	// Fallback: re-marshal and unmarshal.
	b, err := json.Marshal(schema)
	if err != nil {
		return emptySchema()
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return emptySchema()
	}
	return m
}

// mcpResultToString converts an MCP CallToolResult to a string suitable
// for returning as a tool result.
func mcpResultToString(result *mcpsdk.CallToolResult) string {
	if result == nil {
		return ""
	}

	var parts []string
	for _, c := range result.Content {
		switch ct := c.(type) {
		case *mcpsdk.TextContent:
			parts = append(parts, ct.Text)
		default:
			// For non-text content, marshal to JSON as best-effort.
			b, err := json.Marshal(c)
			if err != nil {
				parts = append(parts, fmt.Sprintf("[%T]", c))
			} else {
				parts = append(parts, string(b))
			}
		}
	}
	if len(parts) == 0 && result.StructuredContent != nil {
		if b, err := json.Marshal(result.StructuredContent); err == nil {
			parts = append(parts, string(b))
		}
	}

	if result.IsError {
		return "[MCP Error] " + strings.Join(parts, "\n")
	}
	return strings.Join(parts, "\n")
}

// commandTerminateDuration bounds how long a stdio MCP transport's Close waits
// for the server to exit (after closing its stdin) before escalating to SIGTERM.
// Zero means the SDK default (5s). It is the dominant cost of tearing down a
// stdio server that does not exit promptly on stdin-EOF, so tests shrink it to
// avoid paying ~5s per server on cleanup.
var commandTerminateDuration time.Duration

// transportForConfigWithEnv creates the appropriate MCP transport for a config.
// Production passes os.Environ; callers that need hermetic transport assembly
// can supply a fixed base environment.
func transportForConfigWithEnv(cfg mcpconfig.ServerConfig, environ func() []string) (mcpsdk.Transport, error) {
	return transportForConfigWithEnvAuth(cfg, environ, nil)
}

// transportForConfigWithEnvAuth is transportForConfigWithEnv with the shared
// OAuth authenticator threaded into the http/sse builder. A nil authenticator
// and no oauth configuration keep the unauthenticated static transport path.
func transportForConfigWithEnvAuth(cfg mcpconfig.ServerConfig, environ func() []string, auth *mcpauth.Authenticator) (mcpsdk.Transport, error) {
	switch cfg.Type {
	case "stdio", "":
		if cfg.Command == "" {
			return nil, errors.New("stdio transport requires a command")
		}
		cmd := exec.Command(cfg.Command, cfg.Args...) //nolint:noctx // MCP SDK's CommandTransport.Connect(ctx) owns the server process lifecycle
		// Always materialize the supplied parent environment. Besides keeping a
		// deterministic construction seam, this makes an empty configured map
		// mean "inherit this supplied environment", never the caller's ambient one.
		cmd.Env = mergeEnvInto(environ(), cfg.Env)
		return &mcpsdk.CommandTransport{Command: cmd, TerminateDuration: commandTerminateDuration}, nil

	case "sse", "http":
		if auth == nil && cfg.OAuth == nil && cfg.OAuthEligible() {
			// Even when the OAuth store is unavailable, keep the standalone-GET
			// setup bound and DELETE cleanup timeout from BuildServerTransport.
			fallback := cfg
			fallback.DisableOAuth = true
			return mcphttp.BuildServerTransport(fallback, mcphttp.TransportOptions{
				RequestTimeout: serverRequestTimeout,
			})
		}
		return mcphttp.BuildServerTransport(cfg, mcphttp.TransportOptions{
			Auth:           auth,
			RequestTimeout: serverRequestTimeout,
		})

	default:
		return nil, fmt.Errorf("unknown MCP transport type %q", cfg.Type)
	}
}

// mergeEnvInto layers extra over the base env slice: base entries whose key is
// overridden by extra are dropped, then every extra pair is appended. It never
// mutates base.
func mergeEnvInto(base []string, extra map[string]string) []string {
	overrides := make(map[string]bool, len(extra))
	for k := range extra {
		overrides[k] = true
	}

	filtered := make([]string, 0, len(base)+len(extra))
	for _, e := range base {
		key, _, _ := strings.Cut(e, "=")
		if !overrides[key] {
			filtered = append(filtered, e)
		}
	}

	for k, v := range extra {
		filtered = append(filtered, k+"="+v)
	}
	return filtered
}
