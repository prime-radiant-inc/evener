// Package mcphttp holds the HTTP plumbing the MCP connection manager
// (agent/internal/mcp) and the MCP reachability probe (agent/mcpprobe) share, so
// the two cannot drift apart:
//
//   - ClientWithHeaders applies a server's configured HTTP headers to every
//     request for that server's origin, and
//   - BuildTransport builds the http or sse client transport, through that same
//     client and with ErrEndpointRequired and ErrUnsupportedTransport for the two
//     ways a configuration cannot be turned into one, and
//   - BuildServerTransport adds the shared OAuth authenticator around a
//     server's static headers for OAuth-eligible http and sse servers, and
//   - ObserveTransportAuthRefusals wraps an http or sse transport's HTTP
//     client so typed auth failures on GET stream requests reach an observer.
//
// The stdio transport is deliberately not built here: the probe only checks that
// a configured command is on PATH, while the manager starts the process (see
// mcpprobe's package doc).
package mcphttp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/agent/mcpconfig"
)

// ErrEndpointRequired and ErrUnsupportedTransport identify BuildTransport's two
// refusals by identity rather than by message: an http or sse server with no
// endpoint URL, and a transport type this package does not build.
var (
	ErrEndpointRequired     = errors.New("transport requires a url")
	ErrUnsupportedTransport = errors.New("unknown MCP transport type")
)

// BuildTransport returns the SDK client transport for an http or sse server
// endpoint. It is the single construction the MCP connection manager
// (agent/internal/mcp) and the reachability probe (agent/mcpprobe) share, so
// their transport policy — which SDK transport a configured type means, the
// endpoint, whether an empty URL is refused — cannot drift apart (#2396).
//
// kind must be "http" or "sse". stdio is deliberately not built here: the two
// callers need different things from it, because the probe only checks that a
// configured command is on PATH while the manager starts the process inside the
// session sandbox (see mcpprobe's package doc for the probe's stated limits).
//
// client is the HTTP client the transport sends through, and each caller owns
// that decision: the probe passes the per-call client it pools and releases
// (probeHTTPClient, which keeps another component's CloseIdleConnections from
// breaking a handshake in flight, #1486), and the manager passes nil to keep
// the SDK's own client. A nil client with no headers leaves the transport on
// the SDK's client rather than installing an empty wrapper.
func BuildTransport(kind, endpointURL string, headers map[string]string, client *http.Client) (mcpsdk.Transport, error) {
	if len(headers) > 0 {
		client = ClientWithHeaders(client, endpointURL, headers)
	}
	switch kind {
	case "sse":
		if endpointURL == "" {
			return nil, fmt.Errorf("%s %w", kind, ErrEndpointRequired)
		}
		t := &mcpsdk.SSEClientTransport{Endpoint: endpointURL, HTTPClient: client}
		return t, nil

	case "http":
		if endpointURL == "" {
			return nil, fmt.Errorf("%s %w", kind, ErrEndpointRequired)
		}
		t := &mcpsdk.StreamableClientTransport{Endpoint: endpointURL, HTTPClient: client}
		return t, nil

	default:
		return nil, fmt.Errorf("%w %q", ErrUnsupportedTransport, kind)
	}
}

// TransportOptions configures BuildServerTransport. BaseClient is the HTTP
// client under the transport (the probe passes the client it pools and
// releases). Auth supplies the shared OAuth authenticator required for
// OAuth-eligible servers. DisableStandaloneSSE turns off the streamable
// transport's optional standalone GET stream. RequestTimeout bounds selected
// requests for both OAuth and static-header http/sse servers; zero lets a
// request keep its own context lifetime.
type TransportOptions struct {
	BaseClient           *http.Client
	Auth                 *mcpauth.Authenticator
	DisableStandaloneSSE bool
	RequestTimeout       func(*http.Request) time.Duration
}

// SetupPhase bounds the streamable standalone GET response-header wait to a
// connection's setup deadline without imposing a total timeout on healthy open
// streams. Callers attach it to the Connect context with WithSetupPhase and
// call Disarm once setup completes.
type SetupPhase struct {
	ctx      context.Context
	disarmed atomic.Bool
}

// NewSetupPhase creates an armed SetupPhase driven by setupCtx.
func NewSetupPhase(setupCtx context.Context) *SetupPhase {
	return &SetupPhase{ctx: setupCtx}
}

// Disarm marks setup complete so cancelling setupCtx afterward never aborts a
// healthy stream or a later reconnect attempt.
func (p *SetupPhase) Disarm() {
	if p != nil {
		p.disarmed.Store(true)
	}
}

func (p *SetupPhase) active() bool {
	return p != nil && p.ctx != nil && !p.disarmed.Load()
}

func (p *SetupPhase) abortError(fallback error) error {
	if p != nil && p.ctx != nil && p.ctx.Err() != nil {
		return p.ctx.Err()
	}
	if fallback != nil {
		return fallback
	}
	return context.Canceled
}

type setupPhaseContextKey struct{}

// WithSetupPhase attaches phase to ctx so StreamableClientTransport's detached
// connection context still observes the per-server setup deadline while waiting
// for standalone GET response headers.
func WithSetupPhase(ctx context.Context, phase *SetupPhase) context.Context {
	if phase == nil {
		return ctx
	}
	return context.WithValue(ctx, setupPhaseContextKey{}, phase)
}

func setupPhaseFromContext(ctx context.Context) *SetupPhase {
	if ctx == nil {
		return nil
	}
	phase, _ := ctx.Value(setupPhaseContextKey{}).(*SetupPhase)
	return phase
}

// BuildServerTransport returns the SDK client transport for one configured MCP
// server. Static-header and non-http/sse behavior stays compatible with
// BuildTransport. An OAuth-eligible http or sse server requires opts.Auth and
// is served through the authenticator's origin-scoped HTTP client, with the
// server's static headers composed inside that client so both the first
// anonymous request and every authenticated retry carry them. The SDK's
// OAuthHandler is never used; the shared authenticator owns the flow.
func BuildServerTransport(cfg mcpconfig.ServerConfig, opts TransportOptions) (mcpsdk.Transport, error) {
	switch cfg.Type {
	case "http", "sse":
	default:
		return BuildTransport(cfg.Type, cfg.URL, cfg.Headers, opts.BaseClient)
	}
	if cfg.URL == "" {
		return nil, fmt.Errorf("%s %w", cfg.Type, ErrEndpointRequired)
	}

	if cfg.OAuthEligible() {
		if opts.Auth == nil {
			return nil, oauthConfigurationError(cfg.URL, "OAuth authenticator is required for this MCP server")
		}
		client := baseServerClient(opts)
		if len(cfg.Headers) > 0 {
			client = ClientWithHeaders(client, cfg.URL, cfg.Headers)
		}
		oauthConfig := mcpauth.Config{}
		if cfg.OAuth != nil {
			oauthConfig = *cfg.OAuth
		}
		authClient, err := opts.Auth.NewHTTPClient(client, cfg.URL, oauthConfig, mcpauth.ClientOptions{
			RequestTimeout: opts.RequestTimeout,
		})
		if err != nil {
			return nil, err
		}
		client = authClient
		return buildServerTransport(cfg, client, opts)
	}
	client := baseServerClient(opts)
	if len(cfg.Headers) > 0 {
		client = ClientWithHeaders(client, cfg.URL, cfg.Headers)
	}
	if opts.RequestTimeout != nil {
		client = withRequestTimeout(client, opts.RequestTimeout)
	}
	return buildServerTransport(cfg, client, opts)
}

// baseServerClient returns the HTTP client BuildServerTransport starts from
// when opts.BaseClient is unset: a Timeout-zero copy of the authenticator's
// client when it has one, so its transport and TLS roots survive header
// wrapping and streaming requests never inherit client.Timeout, otherwise a
// fresh client over a cloned default transport.
func baseServerClient(opts TransportOptions) *http.Client {
	if opts.BaseClient != nil {
		return opts.BaseClient
	}
	if opts.Auth != nil && opts.Auth.HTTPClient != nil {
		base := *opts.Auth.HTTPClient
		base.Timeout = 0
		return &base
	}
	return &http.Client{Transport: defaultTransportClone()}
}

func defaultTransportClone() http.RoundTripper {
	if transport, ok := http.DefaultTransport.(*http.Transport); ok {
		return transport.Clone()
	}
	return http.DefaultTransport
}

// withRequestTimeout returns a copy of base whose Timeout is zero and whose
// transport bounds each request by timeout, so streaming requests and delayed
// cleanup calls keep their own context lifetime while still being cut off at
// the caller's deadline.
func withRequestTimeout(base *http.Client, timeout func(*http.Request) time.Duration) *http.Client {
	var client http.Client
	if base != nil {
		client = *base
	}
	client.Timeout = 0
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	client.Transport = &requestTimeoutRoundTripper{base: transport, timeout: timeout}
	return &client
}

func buildServerTransport(cfg mcpconfig.ServerConfig, client *http.Client, opts TransportOptions) (mcpsdk.Transport, error) {
	switch cfg.Type {
	case "sse":
		return &mcpsdk.SSEClientTransport{Endpoint: cfg.URL, HTTPClient: client}, nil
	default: // "http"
		if !opts.DisableStandaloneSSE {
			client = clientWithStreamableGETControl(client, nil)
		}
		return &mcpsdk.StreamableClientTransport{
			Endpoint:             cfg.URL,
			HTTPClient:           client,
			DisableStandaloneSSE: opts.DisableStandaloneSSE,
		}, nil
	}
}

// ObserveTransportAuthRefusals returns a copy of an http or sse SDK transport
// whose HTTP client reports typed mcpauth.AuthError failures observed on GET
// requests to observe. It copies the transport and its HTTP client rather than
// mutating either; a nil HTTPClient gets a zero client over
// http.DefaultTransport. Non-http/sse transports and nil typed inputs are
// returned unchanged, and a nil observe callback receives no reports.
func ObserveTransportAuthRefusals(transport mcpsdk.Transport, observe func(*mcpauth.AuthError)) mcpsdk.Transport {
	var observeErr func(error)
	if observe != nil {
		observeErr = func(err error) {
			if authErr, ok := errors.AsType[*mcpauth.AuthError](err); ok {
				observe(authErr)
			}
		}
	}
	return ObserveTransportAuth(transport, observeErr, nil)
}

// ObserveTransportAuth wraps an http or sse transport to report GET auth and
// setup-abort errors to observeError and credential fingerprint bindings from the
// underlying authenticating transport to observeFingerprint.
func ObserveTransportAuth(transport mcpsdk.Transport, observeError func(error), observeFingerprint func(string)) mcpsdk.Transport {
	switch typed := transport.(type) {
	case *mcpsdk.StreamableClientTransport:
		if typed == nil {
			return transport
		}
		copied := *typed
		copied.HTTPClient = clientWithStreamableGETControl(typed.HTTPClient, observeError)
		mcpauth.ObserveCredentialFingerprint(copied.HTTPClient, observeFingerprint)
		return &copied
	case *mcpsdk.SSEClientTransport:
		if typed == nil {
			return transport
		}
		copied := *typed
		copied.HTTPClient = clientWithAuthRefusalObserver(typed.HTTPClient, observeError)
		mcpauth.ObserveCredentialFingerprint(copied.HTTPClient, observeFingerprint)
		return &copied
	default:
		return transport
	}
}

// FenceTransportTeardown fences an http or sse transport's OAuth client so
// session teardown DELETE requests cannot cold-attach a post-login credential
// onto a dying anonymous session.
func FenceTransportTeardown(transport mcpsdk.Transport) {
	switch typed := transport.(type) {
	case *mcpsdk.StreamableClientTransport:
		if typed != nil {
			mcpauth.FenceClientTeardown(typed.HTTPClient)
		}
	case *mcpsdk.SSEClientTransport:
		if typed != nil {
			mcpauth.FenceClientTeardown(typed.HTTPClient)
		}
	}
}

// GuardTransportContext returns a copy of an http or sse SDK transport whose
// outermost HTTP client rejects any request started after ctx has ended. This
// stops detached SDK cleanup requests (notifications/cancelled, DELETE) from
// entering the OAuth authenticator or touching the network once a bounded
// probe deadline has passed, without constraining an already-dispatched
// background refresh.
func GuardTransportContext(ctx context.Context, transport mcpsdk.Transport) mcpsdk.Transport {
	switch typed := transport.(type) {
	case *mcpsdk.StreamableClientTransport:
		if typed == nil {
			return transport
		}
		copied := *typed
		copied.HTTPClient = withContextGuardClient(ctx, typed.HTTPClient)
		return &copied
	case *mcpsdk.SSEClientTransport:
		if typed == nil {
			return transport
		}
		copied := *typed
		copied.HTTPClient = withContextGuardClient(ctx, typed.HTTPClient)
		return &copied
	default:
		return transport
	}
}

type contextGuardRoundTripper struct {
	ctx  context.Context
	base http.RoundTripper
}

func (t *contextGuardRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	if err := t.ctx.Err(); err != nil {
		return nil, err
	}
	return t.base.RoundTrip(request)
}

func (t *contextGuardRoundTripper) Unwrap() http.RoundTripper { return t.base }

func (t *contextGuardRoundTripper) CloseIdleConnections() {
	if c, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

func withContextGuardClient(ctx context.Context, base *http.Client) *http.Client {
	var client http.Client
	if base != nil {
		client = *base
	}
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	client.Transport = &contextGuardRoundTripper{ctx: ctx, base: transport}
	return &client
}

func clientWithStreamableGETControl(client *http.Client, observe func(error)) *http.Client {
	var copied http.Client
	if client != nil {
		copied = *client
	}
	base := copied.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	// Avoid double-wrapping when BuildServerTransport already installed the
	// standalone GET controller; copy it with the caller's observer attached.
	if existing, ok := base.(*streamableGETRoundTripper); ok {
		merged := &streamableGETRoundTripper{base: existing.base, observe: observe}
		if merged.observe == nil {
			merged.observe = existing.observe
		}
		copied.Transport = merged
		return &copied
	}
	copied.Transport = &streamableGETRoundTripper{base: base, observe: observe}
	return &copied
}

// streamableGETRoundTripper enforces two standalone SSE GET invariants on
// StreamableClientTransport without modifying healthy streaming bodies:
//   - While SetupPhase is active, waits for response headers are bounded by
//     the connection's setup deadline; once headers arrive, the body keeps the
//     stream's full lifetime.
//   - Non-transient typed *mcpauth.AuthError refusals (and setup-deadline
//     aborts) return a terminal non-4xx, non-transient text/event-stream
//     response so the SDK's connectSSE loop stops on the first attempt instead
//     of sleeping through five exponential-backoff retries. Transient network
//     errors pass through so healthy stream reconnection is preserved.
type streamableGETRoundTripper struct {
	base    http.RoundTripper
	observe func(error)
}

func (t *streamableGETRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	if request == nil || request.Method != http.MethodGet {
		return t.base.RoundTrip(request)
	}
	phase := setupPhaseFromContext(request.Context())
	req := request
	var (
		mu              sync.Mutex
		headersReceived bool
		abortedBySetup  bool
		cancelHeader    context.CancelFunc
		stopWatch       func() bool
	)
	if phase.active() {
		var headerCtx context.Context
		headerCtx, cancelHeader = context.WithCancel(request.Context())
		abort := func() {
			mu.Lock()
			if !headersReceived && phase.active() {
				abortedBySetup = true
				cancelHeader()
			}
			mu.Unlock()
		}
		stopWatch = context.AfterFunc(phase.ctx, abort)
		if phase.ctx.Err() != nil {
			abort()
		}
		req = request.WithContext(headerCtx)
	}

	response, err := t.base.RoundTrip(req)

	var aborted bool
	if cancelHeader != nil {
		mu.Lock()
		headersReceived = true
		aborted = abortedBySetup
		mu.Unlock()
		stopWatch()
	}
	if err != nil {
		if cancelHeader != nil {
			cancelHeader()
		}
		if aborted {
			setupErr := phase.abortError(err)
			if authErr, ok := errors.AsType[*mcpauth.AuthError](err); ok && authErr.Kind != mcpauth.ErrKindTransient {
				if t.observe != nil {
					t.observe(err)
				}
			} else if t.observe != nil {
				t.observe(setupErr)
			}
			if isEventStreamRequest(request) {
				return terminalStandaloneSSEResponse(request), nil
			}
			return nil, setupErr
		}
		if authErr, ok := errors.AsType[*mcpauth.AuthError](err); ok {
			if t.observe != nil {
				t.observe(err)
			}
			if authErr.Kind != mcpauth.ErrKindTransient && isEventStreamRequest(request) {
				return terminalStandaloneSSEResponse(request), nil
			}
		}
		return nil, err
	}

	if aborted {
		setupErr := phase.abortError(nil)
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		if cancelHeader != nil {
			cancelHeader()
		}
		if t.observe != nil {
			t.observe(setupErr)
		}
		if isEventStreamRequest(request) {
			return terminalStandaloneSSEResponse(request), nil
		}
		return nil, setupErr
	}
	if cancelHeader != nil {
		if response == nil || response.Body == nil {
			cancelHeader()
		} else {
			response.Body = &cancelOnCloseBody{ReadCloser: response.Body, cancel: cancelHeader}
		}
	}
	return response, nil
}

func (t *streamableGETRoundTripper) Unwrap() http.RoundTripper { return t.base }

func (t *streamableGETRoundTripper) CloseIdleConnections() {
	if closer, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func isEventStreamRequest(request *http.Request) bool {
	if request == nil {
		return false
	}
	for _, value := range request.Header.Values("Accept") {
		if strings.Contains(strings.ToLower(value), "text/event-stream") {
			return true
		}
	}
	return false
}

func terminalStandaloneSSEResponse(request *http.Request) *http.Response {
	return &http.Response{
		StatusCode: http.StatusNotImplemented,
		Status:     "501 Not Implemented",
		Proto:      "HTTP/1.1",
		ProtoMajor: 1,
		ProtoMinor: 1,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       http.NoBody,
		Request:    request,
	}
}

func clientWithAuthRefusalObserver(client *http.Client, observe func(error)) *http.Client {
	var copied http.Client
	if client != nil {
		copied = *client
	}
	base := copied.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	copied.Transport = &authRefusalRoundTripper{base: base, observe: observe}
	return &copied
}

type authRefusalRoundTripper struct {
	base    http.RoundTripper
	observe func(error)
}

func (t *authRefusalRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := t.base.RoundTrip(request)
	if err != nil && request != nil && request.Method == http.MethodGet && t.observe != nil {
		if _, ok := errors.AsType[*mcpauth.AuthError](err); ok {
			t.observe(err)
		}
	}
	return response, err
}

func (t *authRefusalRoundTripper) Unwrap() http.RoundTripper { return t.base }

func (t *authRefusalRoundTripper) CloseIdleConnections() {
	if closer, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

type requestTimeoutRoundTripper struct {
	base    http.RoundTripper
	timeout func(*http.Request) time.Duration
}

func (t *requestTimeoutRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	var duration time.Duration
	if t.timeout != nil {
		duration = t.timeout(request)
	}
	if duration <= 0 {
		return t.base.RoundTrip(request)
	}
	ctx, cancel := context.WithTimeout(request.Context(), duration)
	response, err := t.base.RoundTrip(request.WithContext(ctx))
	if err != nil {
		cancel()
		return nil, err
	}
	if response == nil || response.Body == nil {
		cancel()
		return response, nil
	}
	response.Body = &cancelOnCloseBody{ReadCloser: response.Body, cancel: cancel}
	return response, nil
}

func (t *requestTimeoutRoundTripper) Unwrap() http.RoundTripper { return t.base }

func (t *requestTimeoutRoundTripper) CloseIdleConnections() {
	if c, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

type cancelOnCloseBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelOnCloseBody) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

// oauthConfigurationError builds the typed configuration failure
// BuildServerTransport returns before any authentication attempt.
func oauthConfigurationError(endpointURL, message string) *mcpauth.AuthError {
	resource := endpointURL
	if canonical, err := mcpauth.CanonicalEndpoint(endpointURL); err == nil {
		resource = canonical
	}
	return &mcpauth.AuthError{
		Kind:     mcpauth.ErrKindConfiguration,
		Resource: resource,
		Message:  message,
	}
}

// HeaderRoundTripper wraps an http.RoundTripper to inject Headers into a
// request before delegating to Base. Headers are injected only into requests
// whose normalized origin (scheme, case-insensitive host, effective port)
// matches Origin, so a redirect to a different origin cannot re-add credentials
// the http.Client would otherwise withhold. The zero Origin injects nothing: an
// unscoped wrapper would leak to every origin, so callers must supply a
// concrete one.
type HeaderRoundTripper struct {
	Base    http.RoundTripper
	Origin  string // normalized scheme://host:port that scopes injection; empty injects nothing
	Headers map[string]string
}

// RoundTrip implements http.RoundTripper. It injects Headers into a clone of
// req so the caller-owned request is never mutated, as the RoundTripper
// contract requires.
func (h *HeaderRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	if h.Origin != "" && originOf(req.URL) == h.Origin {
		for k, v := range h.Headers {
			clone.Header.Set(k, v)
		}
	}
	return h.Base.RoundTrip(clone)
}

func (h *HeaderRoundTripper) Unwrap() http.RoundTripper { return h.Base }

// CloseIdleConnections delegates to Base when it supports idle-connection
// cleanup, so http.Client.CloseIdleConnections keeps working through the
// wrapper instead of becoming a no-op.
func (h *HeaderRoundTripper) CloseIdleConnections() {
	if c, ok := h.Base.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

// originOf returns u's normalized origin — lowercased scheme and hostname plus
// the effective port (the scheme default when u omits one) — joined with
// net.JoinHostPort so an IPv6 host is bracketed unambiguously. It returns ""
// when u has no scheme or hostname, which callers treat as "injects nothing".
func originOf(u *url.URL) string {
	if u == nil {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	if scheme == "" || host == "" {
		return ""
	}
	port := u.Port()
	if port == "" {
		switch scheme {
		case "http":
			port = "80"
		case "https":
			port = "443"
		default:
			return ""
		}
	}
	return scheme + "://" + net.JoinHostPort(host, port)
}

// ClientWithHeaders returns a copy of base (a fresh client when base is nil)
// whose transport injects headers into requests for the server identified by
// endpointURL. base is left untouched; when base's transport is nil the wrapper
// falls back to http.DefaultTransport.
//
// Injection is scoped to endpointURL's normalized origin (scheme,
// case-insensitive host, effective port) so a redirect to a different origin
// does not carry the configured headers: http.Client withholds sensitive
// headers (Authorization, Cookie, ...) on a cross-host redirect, and an
// unscoped transport would immediately re-add them, leaking credentials to the
// redirect target. An unparseable or hostless endpointURL yields an origin of
// "", which injects nothing, so a bad URL fails closed rather than leaking to
// every origin.
func ClientWithHeaders(base *http.Client, endpointURL string, headers map[string]string) *http.Client {
	client := http.Client{}
	if base != nil {
		client = *base
	}
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	u, err := url.Parse(endpointURL)
	if err != nil {
		u = nil
	}
	client.Transport = &HeaderRoundTripper{
		Base:    transport,
		Origin:  originOf(u),
		Headers: headers,
	}
	return &client
}
