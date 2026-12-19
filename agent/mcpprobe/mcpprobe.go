// Package mcpprobe checks whether configured MCP servers currently look
// reachable, without registering them for real use. It replaces the
// orphaned cmd/evener-hub/internal/mcpstatus, whose http/sse probe treated any
// HTTP response — even a 400 or a 200 with a garbage body — as "available"
// because it only ever did a HEAD-then-GET, never a real MCP handshake.
// Probe fixes exactly that: for http/sse servers it runs the actual MCP
// initialize handshake via mcpsdk.Client.Connect, so a 200 response that
// isn't a valid MCP initialize response reads as "unreachable", not
// "available".
//
// Probe states its own limits rather than overclaiming what a green result
// means:
//
//   - For http/sse servers, a successful initialize handshake ("available")
//     cannot certify per-tool success: a server can complete initialize and
//     still error on real tool calls (e.g. an auth-gated proxy that 400s on
//     tools/call while initialize itself succeeds). The per-row Error field,
//     when set, is what surfaces that class of failure — Status alone does
//     not.
//   - For stdio servers, "available" only means the configured command is
//     present on PATH (command-present). Probe does not spawn or connect to
//     the process, so command-present cannot certify connectability — the
//     command could still fail to speak MCP once actually launched.
//   - Each handshake is bounded by Probe's own per-server timeout, deliberately
//     shorter than the bound the runtime manager gives one server: a probe
//     answers for a whole configured set, reports each server separately, and
//     must not be slowed by one unreachable server, while a session's connect
//     may reasonably wait longer for the one server it needs.
//   - Probe reports on the configuration it is handed. The settings overview
//     hands it the servers of one config file while a session connects to the
//     merged layered set, so a server name shadowed by a higher layer can be
//     probed as one definition and connected as another (#4428).
//
// Results reflect what this probe observes from wherever it runs (typically
// the hub process) at the moment it runs. If the daemon that will actually
// launch or reach a server has a different PATH or network reachability,
// its live behavior can diverge from what Probe reported here.
package mcpprobe

import (
	"context"
	"fmt"
	"net/http"
	"os/exec"
	"regexp"
	"sync"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"primeradiant.com/evener/agent/internal/mcphttp"
	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/agent/mcpconfig"
)

// probeTimeout bounds each individual server probe so one slow or hung
// server cannot delay or starve the others.
const probeTimeout = 3 * time.Second

// probeDeps contains the external boundaries used by one Probe call. It is
// passed by value to keep test configuration local to that call; production
// supplies the normal lookup and Probe's per-call client.
type probeDeps struct {
	lookupPath func(string) (string, error)
	httpClient *http.Client
	auth       *mcpauth.Authenticator
	timeout    time.Duration
	oauth      bool
}

// Result reports the reachability of one configured MCP server.
type Result struct {
	Name          string                // from ServerConfig.Name
	Transport     string                // "stdio", "sse", or "http" (Type "" normalizes to "stdio")
	Status        string                // "available" / "unreachable" / "missing" (stdio command not on PATH) / "needs_auth"
	Error         string                // populated whenever Status isn't "available"; empty otherwise
	AuthErrorKind mcpauth.AuthErrorKind // typed OAuth error kind when probe encountered an AuthError
	AuthIssuer    string                // authoritative OAuth issuer reported by the probe's AuthError, if any
}

// ProbeOptions configures the probe call. Auth, HTTPClient, and Timeout select
// the OAuth-aware path used to check signed-in servers without starting any
// interactive login; a zero Timeout uses probeTimeout. LookupPath overrides the
// invoking process PATH for stdio command-present checks.
type ProbeOptions struct {
	Auth       *mcpauth.Authenticator
	HTTPClient *http.Client
	Timeout    time.Duration
	LookupPath func(string) (string, error)
}

// Probe checks every configured MCP server in parallel — one goroutine per
// config, each under its own probeTimeout derived from ctx — and reports
// whether each currently looks reachable. See the package doc for what
// "available" does and does not certify.
//
// With no options, Probe keeps the anonymous probe path: http and sse servers
// are contacted without OAuth. When options are supplied (the first is used
// when more than one is passed), the probe clones and pools the base client,
// builds server transports through mcphttp.BuildServerTransport with auth,
// disables the streamable transport's optional standalone GET, and bounds
// setup, discovery and DELETE cleanup by the per-server timeout.
//
// results is preallocated to len(configs) and each goroutine writes exactly
// one index (results[i], matching configs[i]), so the returned slice is
// always in config order regardless of which probe finishes first — no
// mutex is needed on results itself, since every index has exactly one
// writer and results is only read after wg.Wait() establishes
// happens-before (mirrors agent/internal/mcp's NewManager).
func Probe(ctx context.Context, configs []mcpconfig.ServerConfig, opts ...ProbeOptions) []Result {
	if len(opts) == 0 {
		client, release := probeHTTPClient()
		defer release()
		return probeWithDeps(ctx, configs, probeDeps{
			lookupPath: exec.LookPath,
			httpClient: client,
			timeout:    probeTimeout,
		})
	}
	options := opts[0]
	baseClient := options.HTTPClient
	if baseClient == nil && options.Auth != nil && options.Auth.HTTPClient != nil {
		authClient := *options.Auth.HTTPClient
		authClient.Timeout = 0
		baseClient = &authClient
	}
	client, release := probeOptionsHTTPClient(baseClient)
	defer release()
	lookupPath := options.LookupPath
	if lookupPath == nil {
		lookupPath = exec.LookPath
	}
	return probeWithDeps(ctx, configs, probeDeps{
		lookupPath: lookupPath,
		httpClient: client,
		auth:       options.Auth,
		timeout:    options.timeout(),
		oauth:      options.Auth != nil || options.HTTPClient != nil || options.Timeout != 0,
	})
}

// probeHTTPClient returns the client the http/sse probes of one Probe call
// share, and the function that releases its connection pool afterwards.
// Pooling probe connections in http.DefaultTransport would let any other
// component's CloseIdleConnections break a handshake in flight (#1486; the
// net/http window is described on
// TestProbe_HTTP_ProcessWideIdleConnClose_Available), and releasing the pool
// is what stops the probe leaking keep-alive connections to every configured
// server. Cloning keeps DefaultTransport's proxy, dial and TLS settings. A
// DefaultTransport that is not an *http.Transport (the hub's sandbox tests
// install a deny-all RoundTripper to catch stray network access) has no pool
// of ours to protect and is used as-is.
func probeHTTPClient() (*http.Client, func()) {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return &http.Client{Transport: http.DefaultTransport}, func() {}
	}
	transport := base.Clone()
	return &http.Client{Transport: transport}, transport.CloseIdleConnections
}

// probeOptionsHTTPClient clones and pools the base client supplied through
// ProbeOptions, keeping the caller's client and its connection pool untouched.
func probeOptionsHTTPClient(base *http.Client) (*http.Client, func()) {
	if base == nil {
		return probeHTTPClient()
	}
	client := *base
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	if pooled, ok := transport.(*http.Transport); ok {
		cloned := pooled.Clone()
		client.Transport = cloned
		return &client, cloned.CloseIdleConnections
	}
	client.Transport = transport
	return &client, func() {}
}

func (o ProbeOptions) timeout() time.Duration {
	if o.Timeout > 0 {
		return o.Timeout
	}
	return probeTimeout
}

// probeWithDeps is Probe with its process lookup and HTTP client supplied by
// the caller. Keeping the dependencies per-call means concurrent probes never
// rely on mutable package-global test hooks.
func probeWithDeps(ctx context.Context, configs []mcpconfig.ServerConfig, deps probeDeps) []Result {
	results := make([]Result, len(configs))
	var wg sync.WaitGroup
	wg.Add(len(configs))
	for i, cfg := range configs {
		go func(i int, cfg mcpconfig.ServerConfig) {
			defer wg.Done()
			results[i] = probeOne(ctx, cfg, deps)
		}(i, cfg)
	}
	wg.Wait()
	return results
}

// probeOne probes a single server under its own probeTimeout, derived from
// ctx so a caller-level cancellation still cuts every in-flight probe short.
// Its external process and transport boundaries arrive in deps; a nil
// httpClient retains the SDK's default-client behavior.
func probeOne(ctx context.Context, cfg mcpconfig.ServerConfig, deps probeDeps) Result {
	transport := cfg.Type
	if transport == "" {
		transport = "stdio"
	}
	r := Result{Name: cfg.Name, Transport: transport}

	timeout := deps.timeout
	if timeout <= 0 {
		timeout = probeTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	switch transport {
	case "stdio":
		// Command-present only: mcpprobe does not spawn the process (see
		// package doc limits).
		if _, err := deps.lookupPath(cfg.Command); err != nil {
			r.Status = "missing"
			r.Error = err.Error()
			return r
		}
		r.Status = "available"
		return r

	case "sse", "http":
		var (
			clientTransport mcpsdk.Transport
			err             error
		)
		if deps.oauth {
			clientTransport, err = transportForProbeWithAuth(ctx, cfg, deps)
		} else {
			clientTransport, err = transportForProbe(cfg, deps)
		}
		if err != nil {
			r.Status, r.Error, r.AuthErrorKind, r.AuthIssuer = classifyProbeError(err)
			return r
		}
		clientTransport = mcphttp.GuardTransportContext(ctx, clientTransport)
		client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "evener-mcpprobe", Version: "v1"}, nil)
		session, err := client.Connect(ctx, clientTransport, nil)
		if err != nil {
			r.Status, r.Error, r.AuthErrorKind, r.AuthIssuer = classifyProbeError(err)
			return r
		}
		closeSessionWithin(ctx, session) // probe only: nothing further to do with a live session
		r.Status = "available"
		return r

	default:
		r.Status = "unreachable"
		r.Error = fmt.Sprintf("unknown MCP transport type %q", transport)
		return r
	}
}

// transportForProbe builds the client transport for an http/sse config through
// the shared builder, so the probe and the connection manager construct
// transports the same way (agent/internal/mcphttp). The probe passes the client
// it pools for the call; probeOne handles stdio through its lookup dependency.
func transportForProbe(cfg mcpconfig.ServerConfig, deps probeDeps) (mcpsdk.Transport, error) {
	return mcphttp.BuildTransport(cfg.Type, cfg.URL, cfg.Headers, deps.httpClient)
}

// transportForProbeWithAuth builds the OAuth-aware probe transport with
// per-request deadlines bounded by ctx and standalone SSE disabled.
func transportForProbeWithAuth(ctx context.Context, cfg mcpconfig.ServerConfig, deps probeDeps) (mcpsdk.Transport, error) {
	deadline, hasDeadline := ctx.Deadline()
	requestTimeout := func(request *http.Request) time.Duration {
		if request.Method == http.MethodGet || !hasDeadline {
			return 0
		}
		if remaining := time.Until(deadline); remaining > 0 {
			return remaining
		}
		return time.Millisecond
	}
	return mcphttp.BuildServerTransport(cfg, mcphttp.TransportOptions{
		BaseClient:           deps.httpClient,
		Auth:                 deps.auth,
		DisableStandaloneSSE: true,
		RequestTimeout:       requestTimeout,
	})
}

// closeSessionWithin bounds probe session cleanup so a delayed DELETE request
// cannot hold the probe past its per-server timeout.
func closeSessionWithin(ctx context.Context, session *mcpsdk.ClientSession) {
	if session == nil {
		return
	}
	done := make(chan struct{})
	go func() {
		_ = session.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// classifyProbeError maps a transport or handshake error to a probe status.
// Settled auth-refusal kinds map to needs_auth even when their wrapped cause
// is a refresh timeout; transient timed-out or canceled work and every other
// non-refusal error map to unreachable. Typed auth failures are returned with
// the AuthError's sanitized text.
func classifyProbeError(err error) (status, message string, authKind mcpauth.AuthErrorKind, authIssuer string) {
	if authErr := primaryProbeAuthError(err); authErr != nil {
		if authErr.Kind.NeedsUserAuth() {
			return "needs_auth", authErr.Error(), authErr.Kind, authErr.Issuer
		}
		return "unreachable", authErr.Error(), authErr.Kind, authErr.Issuer
	}
	return "unreachable", sanitizeProbeMessage(err.Error()), "", ""
}

var probeURLPattern = regexp.MustCompile(`https?://[^\s"'<>]+`)

// sanitizeProbeMessage keeps the diagnostic category but strips credential
// components from URLs embedded in untyped transport errors.
func sanitizeProbeMessage(message string) string {
	return probeURLPattern.ReplaceAllStringFunc(message, mcpauth.SanitizeURLForDisplay)
}

func primaryProbeAuthError(err error) *mcpauth.AuthError {
	var first, config *mcpauth.AuthError
	var walk func(error)
	walk = func(e error) {
		if e == nil || config != nil {
			return
		}
		if authErr, ok := e.(*mcpauth.AuthError); ok { //nolint:errorlint // intentionally inspects top-level sibling AuthErrors without descending into AuthError.Err
			if first == nil {
				first = authErr
			}
			if authErr.Kind == mcpauth.ErrKindConfiguration {
				config = authErr
			}
			return
		}
		switch unwrapped := e.(type) { //nolint:errorlint // intentionally traverses multi/single Unwrap wrappers
		case interface{ Unwrap() []error }:
			for _, child := range unwrapped.Unwrap() {
				walk(child)
			}
		case interface{ Unwrap() error }:
			walk(unwrapped.Unwrap())
		}
	}
	walk(err)
	if config != nil {
		return config
	}
	return first
}
