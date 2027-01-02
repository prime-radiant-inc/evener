// Package oauthservertest provides shared test scaffolding for tests that
// stand up a local scripted OAuth authorization server: scripted responses,
// authorization-server and protected-resource metadata documents, token
// endpoint success payloads, request holds, and a TLS client trusting the
// test servers' certificates.
//
// Everything here depends only on the standard library, never on package
// mcpauth or any other package under test. That constraint is load-bearing: a
// package mcpauth test file that imports a helper package which in turn
// imported mcpauth would form a test import cycle. Keeping this package free
// of mcpauth lets white-box and black-box tests across agent packages use it.
package oauthservertest

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

// ScriptResponse describes one scripted response from a Server.
// Status defaults to 200. JSON is marshaled as the response body when non-nil;
// otherwise Body is written verbatim. The {{base}} placeholder in both JSON and
// raw bodies expands to the test server's base URL. Before runs after any
// request hold and before the response is written. Returning true means the
// hook wrote the response itself.
type ScriptResponse struct {
	Status  int
	JSON    any
	Body    string
	Headers map[string]string
	Before  func(http.ResponseWriter, *http.Request) bool
}

// Script maps exact request paths to scripted responses. Responses for a
// path are consumed in order and the last response repeats. Unscripted paths
// return 404. Build scripts with NewScript and Handle/HandleJSON.
type Script struct {
	routes map[string][]ScriptResponse
}

func NewScript() *Script {
	return &Script{
		routes: make(map[string][]ScriptResponse),
	}
}

// Handle scripts one or more responses for the exact request path.
func (s *Script) Handle(path string, responses ...ScriptResponse) *Script {
	if s.routes == nil {
		s.routes = make(map[string][]ScriptResponse)
	}
	s.routes[path] = responses
	return s
}

// HandleJSON scripts a 200 JSON response for the exact request path.
func (s *Script) HandleJSON(path string, body any) *Script {
	return s.Handle(path, ScriptResponse{JSON: body})
}

func (s *Script) route(path string) []ScriptResponse {
	if s == nil || s.routes == nil {
		return nil
	}
	return s.routes[path]
}

// AuthServerMetadata returns a minimal valid authorization server metadata
// document whose issuer is the given value and whose endpoints live on the test
// server.
func AuthServerMetadata(issuer string) map[string]any {
	return map[string]any{
		"issuer":                           issuer,
		"authorization_endpoint":           "{{base}}/authorize",
		"token_endpoint":                   "{{base}}/token",
		"code_challenge_methods_supported": []string{"S256"},
	}
}

// AuthServerMetadataAt returns an authorization server metadata document
// advertising RFC 9207 iss support whose endpoints live under base.
func AuthServerMetadataAt(base, issuer string) map[string]any {
	return map[string]any{
		"issuer":                           issuer,
		"authorization_endpoint":           base + "/authorize",
		"token_endpoint":                   base + "/token",
		"code_challenge_methods_supported": []string{"S256"},
		"authorization_response_iss_parameter_supported": true,
	}
}

// TokenSuccess returns a standard OAuth token success JSON payload.
func TokenSuccess(accessToken, refreshToken, scope string) map[string]any {
	body := map[string]any{
		"access_token": accessToken,
		"token_type":   "Bearer",
		"expires_in":   3600,
	}
	if refreshToken != "" {
		body["refresh_token"] = refreshToken
	}
	if scope != "" {
		body["scope"] = scope
	}
	return body
}

// QuietTLSServer starts a local TLS server with suppressed stdlib ErrorLog.
func QuietTLSServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(handler)
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

// NewTLSClient returns a client trusting the supplied TLS test servers'
// certificates and rejecting certificates signed by any other CA.
func NewTLSClient(t *testing.T, servers ...*httptest.Server) *http.Client {
	t.Helper()
	pool := x509.NewCertPool()
	for _, srv := range servers {
		cert := srv.Certificate()
		if cert == nil {
			t.Fatalf("test server %s has no TLS certificate", srv.URL)
		}
		pool.AddCert(cert)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: pool}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport}
}

// RecordedRequest is one request received by a Server.
type RecordedRequest struct {
	Method   string
	Path     string
	RawQuery string
	Header   http.Header
	Body     []byte
}

// Server is a scripted OAuth server with a Client that reaches it.
// It records every request and serves responses from the script.
type Server struct {
	URL        string
	Client     *http.Client
	HTTPServer *httptest.Server

	script   *Script
	t        *testing.T
	mu       sync.Mutex
	requests []RecordedRequest
	served   map[string]int
	hold     *RequestHold
}

// RequestHold pauses one selected request until Release is called.
type RequestHold struct {
	path        string
	at          int
	mu          sync.Mutex
	seen        int
	held        chan struct{}
	release     chan struct{}
	releaseOnce sync.Once
}

func NewRequestHold(path string, at int) *RequestHold {
	return &RequestHold{
		path:    path,
		at:      at,
		held:    make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (h *RequestHold) Release() {
	h.releaseOnce.Do(func() { close(h.release) })
}

func (h *RequestHold) Held() <-chan struct{} { return h.held }

func (h *RequestHold) claim(path string) bool {
	if path != h.path {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.seen++
	if h.seen != h.at {
		return false
	}
	close(h.held)
	return true
}

func (h *RequestHold) wait() { <-h.release }

// NewServer starts a local TLS server that serves scripted PRM,
// AS metadata, token, registration, and document responses. Requests are
// recorded for assertions; an optional hold pauses a selected request until
// Release. The server is closed by t.Cleanup.
func NewServer(t *testing.T, script *Script, holds ...*RequestHold) *Server {
	t.Helper()
	server := newScriptedServer(t, script, holds...)
	httpServer := QuietTLSServer(t, http.HandlerFunc(server.handle))
	server.URL = httpServer.URL
	server.Client = httpServer.Client()
	server.HTTPServer = httpServer
	return server
}

// NewInMemoryServer is NewServer without a socket, so a test can use it inside
// a testing/synctest bubble. Client reaches it at any https URL.
func NewInMemoryServer(t *testing.T, script *Script) *Server {
	t.Helper()
	server := newScriptedServer(t, script)
	server.HTTPServer = httptest.NewTestServer(t, http.HandlerFunc(server.handle))
	server.Client = server.HTTPServer.Client()
	server.URL = "https://oauth.example.com"
	return server
}

func newScriptedServer(t *testing.T, script *Script, holds ...*RequestHold) *Server {
	if script == nil {
		script = NewScript()
	}
	server := &Server{
		script: script,
		t:      t,
		served: make(map[string]int),
	}
	if len(holds) > 0 {
		server.hold = holds[0]
	}
	return server
}

// ServeMetadata scripts the protected resource metadata and authorization
// server metadata routes for resource on the server.
func (s *Server) ServeMetadata(resource string) {
	s.script.HandleJSON("/prm", map[string]any{
		"resource":              resource,
		"authorization_servers": []string{s.URL},
		"scopes_supported":      []string{"files:read", "files:write"},
	})
	metadata := AuthServerMetadata(s.URL)
	metadata["registration_endpoint"] = s.URL + "/register"
	s.script.HandleJSON("/.well-known/oauth-authorization-server", metadata)
}

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read request body", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.requests = append(s.requests, RecordedRequest{
		Method:   r.Method,
		Path:     r.URL.Path,
		RawQuery: r.URL.RawQuery,
		Header:   r.Header.Clone(),
		Body:     body,
	})
	held := s.hold != nil && s.hold.claim(r.URL.Path)
	responses := s.script.route(r.URL.Path)
	var response ScriptResponse
	if len(responses) > 0 {
		index := s.served[r.URL.Path]
		if index < len(responses)-1 {
			s.served[r.URL.Path] = index + 1
		}
		response = responses[index]
	}
	s.mu.Unlock()
	if held {
		s.hold.wait()
	}

	if len(responses) == 0 {
		http.NotFound(w, r)
		return
	}
	if response.Before != nil && response.Before(w, r) {
		return
	}
	status := response.Status
	if status == 0 {
		status = http.StatusOK
	}
	for name, value := range response.Headers {
		w.Header().Set(name, value)
	}
	if response.JSON != nil {
		data, marshalErr := json.Marshal(response.JSON)
		if marshalErr != nil {
			s.t.Errorf("marshal scripted JSON response for %s: %v", r.URL.Path, marshalErr)
			http.Error(w, "script error", http.StatusInternalServerError)
			return
		}
		data = bytes.ReplaceAll(data, []byte("{{base}}"), []byte(s.URL))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(data)
		return
	}
	if response.Body != "" {
		if w.Header().Get("Content-Type") == "" {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, strings.ReplaceAll(response.Body, "{{base}}", s.URL))
		return
	}
	w.WriteHeader(status)
}

// Requests returns a snapshot of every request the server has received.
func (s *Server) Requests() []RecordedRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

// RequestsAt returns a snapshot of requests received for exact path.
func (s *Server) RequestsAt(path string) []RecordedRequest {
	var matched []RecordedRequest
	for _, request := range s.Requests() {
		if request.Path == path {
			matched = append(matched, request)
		}
	}
	return matched
}

// RequestPaths returns the request paths in arrival order.
func (s *Server) RequestPaths() []string {
	requests := s.Requests()
	paths := make([]string, len(requests))
	for i, request := range requests {
		paths[i] = request.Path
	}
	return paths
}

// ResetRequests clears the recorded request log.
func (s *Server) ResetRequests() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = nil
}

// Lock and Unlock guard the live response cursor map returned by Served, so a
// test can rewind a scripted path between requests.
func (s *Server) Lock()   { s.mu.Lock() }
func (s *Server) Unlock() { s.mu.Unlock() }

// Served returns the live map from request path to the index of the next
// scripted response. Callers read or mutate it while holding Lock.
func (s *Server) Served() map[string]int { return s.served }
