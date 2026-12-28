package mcp

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/agent/mcpconfig"
)

// registerOAuthSessionRefreshRejection makes oauth reject token refreshes with
// invalid_grant.
func registerOAuthSessionRefreshRejection(oauth *managerOAuthServer) {
	oauth.handle("/token", func(w http.ResponseWriter, _ *http.Request) {
		writeManagerJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
	})
}

// oauthSessionConfig returns the OAuth HTTP ServerConfig for srv.
func oauthSessionConfig(name string, srv *httptest.Server) mcpconfig.ServerConfig {
	return mcpconfig.ServerConfig{
		Name:  name,
		Type:  "http",
		URL:   srv.URL,
		OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
	}
}

// oauthSessionFixture bundles the authorization server, TLS MCP echo server,
// credential store and server config shared by the OAuth session scenarios.
type oauthSessionFixture struct {
	oauth    *managerOAuthServer
	srv      *httptest.Server
	endpoint string
	store    *mcpauth.Store
	auth     *mcpauth.Authenticator
	cfg      mcpconfig.ServerConfig
}

// oauthSessionOptions configures the shared OAuth session fixture. By default
// the authorization server rejects token refresh with invalid_grant and the
// store holds one valid token record for token and refresh.
type oauthSessionOptions struct {
	// name names the MCP echo server and its ServerConfig entry.
	name  string
	reply string
	// oauth is the authorization server for scenarios that need multiple
	// issuers or pre-registered handlers. Nil creates a server and registers
	// its /token handler from tokenHandler or the default invalid_grant
	// rejection.
	oauth *managerOAuthServer
	// extraOAuthServers are additional authorization servers given metadata for
	// the same endpoint and trusted by the fixture's TLS client.
	extraOAuthServers []*managerOAuthServer
	// token and refresh seed the credential store when token is non-empty.
	token   string
	refresh string
	// configureRecord adjusts the seeded token record before it is saved.
	configureRecord func(*mcpauth.TokenRecord)
	// configureAuth runs after the store and authenticator are created and
	// before the token record is saved, so scenarios can bind their token
	// manager before the manager builds its HTTP transport.
	configureAuth func(*oauthSessionFixture)
	// storeRoot overrides the credential store directory; empty keeps the
	// newManagerAuth store under t.TempDir()/mcp-oauth.
	storeRoot string
	// tokenHandler replaces the invalid_grant /token handler on a
	// fixture-created authorization server.
	tokenHandler http.HandlerFunc
	// withoutTokenEndpoint leaves /token unregistered on a fixture-created
	// authorization server.
	withoutTokenEndpoint bool
	// withoutMetadata skips registering the /prm and authorization-server
	// metadata handlers when the scenario serves its own metadata routes.
	withoutMetadata bool
	// withoutConfig skips building the default OAuth ServerConfig when the
	// scenario builds its own configurations.
	withoutConfig bool
	// beforeMCPServer runs after the authorization servers are created and
	// before the MCP echo server is created, so scenarios can register cleanup
	// callbacks in the order their inline setup used.
	beforeMCPServer func()
	// wrap builds the middleware around the MCP echo server. Its handler runs
	// after the fixture is built, so it may read f.endpoint and other fields
	// while serving requests.
	wrap func(*oauthSessionFixture) func(http.Handler) http.Handler
}

func newOAuthSessionFixture(t *testing.T, opts oauthSessionOptions) *oauthSessionFixture {
	t.Helper()
	oauth := opts.oauth
	if oauth == nil {
		oauth = newManagerOAuthServer(t)
		switch {
		case opts.tokenHandler != nil:
			oauth.handle("/token", opts.tokenHandler)
		case !opts.withoutTokenEndpoint:
			registerOAuthSessionRefreshRejection(oauth)
		}
	}
	if opts.beforeMCPServer != nil {
		opts.beforeMCPServer()
	}
	f := &oauthSessionFixture{oauth: oauth}
	f.srv = newManagerTestMCPTLSServer(t, "http", newManagerEchoServer(opts.name, opts.reply, nil), opts.wrap(f))
	f.endpoint = managerCanonicalEndpoint(t, f.srv.URL)
	if !opts.withoutMetadata {
		oauth.serveMetadata(f.endpoint)
	}
	authServers := []*httptest.Server{oauth.srv}
	for _, extra := range opts.extraOAuthServers {
		if !opts.withoutMetadata {
			extra.serveMetadata(f.endpoint)
		}
		authServers = append(authServers, extra.srv)
	}
	authServers = append(authServers, f.srv)
	if opts.storeRoot != "" {
		store, err := mcpauth.OpenStore(opts.storeRoot)
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		f.store = store
		f.auth = mcpauth.NewAuthenticator(store, newManagerTestTLSClient(t, authServers...))
	} else {
		f.store, f.auth = newManagerAuth(t, authServers...)
	}
	if opts.configureAuth != nil {
		opts.configureAuth(f)
	}
	if opts.token != "" {
		record := managerTokenRecord(oauth.srv.URL, f.endpoint, opts.token, opts.refresh)
		if opts.configureRecord != nil {
			opts.configureRecord(&record)
		}
		saveManagerAuthToken(t, f.store, record)
	}
	if !opts.withoutConfig {
		f.cfg = oauthSessionConfig(opts.name, f.srv)
	}
	return f
}

// newManagerWithRegisteredTools starts an auth-backed manager for cfg and
// registers its tools. The caller owns closing the returned manager.
func newManagerWithRegisteredTools(ctx context.Context, t *testing.T, cfg mcpconfig.ServerConfig, auth *mcpauth.Authenticator) (*Manager, *tool.Registry) {
	t.Helper()
	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
	if len(outcomes) != 0 {
		t.Fatalf("NewManager outcomes = %+v", outcomes)
	}
	reg := tool.NewRegistry()
	if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
		mgr.Close()
		t.Fatalf("RegisterTools outcomes = %+v", regOutcomes)
	}
	return mgr, reg
}

// deadlineOnSignal is a context whose deadline passes when passed is closed. A
// setup limit covers connecting and the handshake too, so a short real one can run
// out before the step a test is about.
type deadlineOnSignal struct {
	context.Context
	passed <-chan struct{}
}

func (c deadlineOnSignal) Done() <-chan struct{} { return c.passed }

func (c deadlineOnSignal) Err() error {
	select {
	case <-c.passed:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func readBodyAndRestore(r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	body, err := io.ReadAll(r.Body)
	_ = r.Body.Close()
	r.Body = io.NopCloser(bytes.NewReader(body))
	return body, err
}
