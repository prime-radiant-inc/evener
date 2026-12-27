package mcpauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"primeradiant.com/evener/internal/testwait"
)

// oauthScriptResponse describes one scripted response from an oauthTestServer.
// Status defaults to 200. JSON is marshaled as the response body when non-nil;
// otherwise Body is written verbatim. The {{base}} placeholder in both JSON and
// raw bodies expands to the test server's base URL. Before runs after any
// request hold and before the response is written. Returning true means the
// hook wrote the response itself.
type oauthScriptResponse struct {
	Status  int
	JSON    any
	Body    string
	Headers map[string]string
	Before  func(http.ResponseWriter, *http.Request) bool
}

// oauthScript maps exact request paths to scripted responses. Responses for a
// path are consumed in order and the last response repeats. Unscripted paths
// return 404. Build scripts with newOAuthScript and handle/handleJSON.
type oauthScript struct {
	routes map[string][]oauthScriptResponse
}

func newOAuthScript() *oauthScript {
	return &oauthScript{
		routes: make(map[string][]oauthScriptResponse),
	}
}

// handle scripts one or more responses for the exact request path.
func (s *oauthScript) handle(path string, responses ...oauthScriptResponse) *oauthScript {
	if s.routes == nil {
		s.routes = make(map[string][]oauthScriptResponse)
	}
	s.routes[path] = responses
	return s
}

// handleJSON scripts a 200 JSON response for the exact request path.
func (s *oauthScript) handleJSON(path string, body any) *oauthScript {
	return s.handle(path, oauthScriptResponse{JSON: body})
}

func (s *oauthScript) route(path string) []oauthScriptResponse {
	if s == nil || s.routes == nil {
		return nil
	}
	return s.routes[path]
}

// oauthAuthServerMetadata returns a minimal valid authorization server metadata
// document whose issuer is the given value and whose endpoints live on the test
// server.
func oauthAuthServerMetadata(issuer string) map[string]any {
	return map[string]any{
		"issuer":                           issuer,
		"authorization_endpoint":           "{{base}}/authorize",
		"token_endpoint":                   "{{base}}/token",
		"code_challenge_methods_supported": []string{"S256"},
	}
}

// oauthAuthServerMetadataAt returns an authorization server metadata document
// advertising RFC 9207 iss support whose endpoints live under base.
func oauthAuthServerMetadataAt(base, issuer string) map[string]any {
	return map[string]any{
		"issuer":                           issuer,
		"authorization_endpoint":           base + "/authorize",
		"token_endpoint":                   base + "/token",
		"code_challenge_methods_supported": []string{"S256"},
		"authorization_response_iss_parameter_supported": true,
	}
}

// flowTestTokenSuccess returns a standard OAuth token success JSON payload.
func flowTestTokenSuccess(accessToken, refreshToken, scope string) map[string]any {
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

// newQuietTLSServer starts a local TLS server with suppressed stdlib ErrorLog.
func newQuietTLSServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(handler)
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

func newStoreTestRoot(t *testing.T) (*Store, string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "mcp-oauth")
	store, err := OpenStore(root)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	return store, root
}

func newTestStore(t *testing.T) *Store {
	t.Helper()
	store, _ := newStoreTestRoot(t)
	return store
}

func saveStoreTestToken(t *testing.T, store *Store, record TokenRecord) {
	t.Helper()
	lock, err := store.AcquireTokenLock(context.Background(), record.Issuer, record.Endpoint)
	if err != nil {
		t.Fatalf("AcquireTokenLock: %v", err)
	}
	defer lock.Unlock()
	if err := lock.Save(record); err != nil {
		t.Fatalf("TokenLock.Save: %v", err)
	}
}

func requireAuthErrorKind(t *testing.T, err error, want ...AuthErrorKind) *AuthError {
	t.Helper()
	if err == nil {
		t.Fatalf("expected *AuthError (%v), got nil", want)
	}
	authErr, ok := errors.AsType[*AuthError](err)
	if !ok {
		t.Fatalf("error %v is not *AuthError", err)
	}
	if len(want) > 0 && !slices.Contains(want, authErr.Kind) {
		t.Fatalf("AuthError kind = %q, want %v (error: %v)", authErr.Kind, want, err)
	}
	return authErr
}

// oauthRecordedRequest is one request received by an oauthTestServer.
type oauthRecordedRequest struct {
	Method   string
	Path     string
	RawQuery string
	Header   http.Header
	Body     []byte
}

// oauthTestServer is a local TLS server with the test CA wired into Client.
// It records every request and serves responses from the script.
type oauthTestServer struct {
	URL    string
	Client *http.Client

	script   *oauthScript
	t        *testing.T
	mu       sync.Mutex
	requests []oauthRecordedRequest
	served   map[string]int
	hold     *oauthRequestHold
}

// oauthRequestHold pauses one selected request until Release is called.
type oauthRequestHold struct {
	path        string
	at          int
	mu          sync.Mutex
	seen        int
	held        chan struct{}
	release     chan struct{}
	releaseOnce sync.Once
}

func newOAuthRequestHold(path string, at int) *oauthRequestHold {
	return &oauthRequestHold{
		path:    path,
		at:      at,
		held:    make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (h *oauthRequestHold) Release() {
	h.releaseOnce.Do(func() { close(h.release) })
}

func (h *oauthRequestHold) Held() <-chan struct{} { return h.held }

func (h *oauthRequestHold) claim(path string) bool {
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

func (h *oauthRequestHold) wait() { <-h.release }

// oauthGate coordinates a scripted response with a test goroutine. Hold marks
// reached and blocks until Release; Wait blocks until reached or Release; Await
// blocks until the request context ends or Release.
type oauthGate struct {
	reached     chan struct{}
	released    chan struct{}
	reachOnce   sync.Once
	releaseOnce sync.Once
}

func newOAuthGate(t *testing.T) *oauthGate {
	t.Helper()
	gate := &oauthGate{
		reached:  make(chan struct{}),
		released: make(chan struct{}),
	}
	t.Cleanup(gate.Release)
	return gate
}

func (g *oauthGate) Reach() {
	g.reachOnce.Do(func() { close(g.reached) })
}

func (g *oauthGate) Reached() <-chan struct{} { return g.reached }

func (g *oauthGate) Release() {
	g.releaseOnce.Do(func() { close(g.released) })
}

func (g *oauthGate) Hold() {
	g.Reach()
	<-g.released
}

func (g *oauthGate) Wait() {
	select {
	case <-g.reached:
	case <-g.released:
	}
}

func (g *oauthGate) Await(ctx context.Context) {
	select {
	case <-ctx.Done():
	case <-g.released:
	}
}

type asyncGetResult struct {
	status int
	err    error
}

func startAsyncGet(client *http.Client, url string, done chan<- asyncGetResult) {
	go func() {
		resp, err := client.Get(url)
		status := 0
		if resp != nil {
			status = resp.StatusCode
			closeResponse(resp)
		}
		done <- asyncGetResult{status: status, err: err}
	}()
}

func getAsync(client *http.Client, url string) <-chan asyncGetResult {
	done := make(chan asyncGetResult, 1)
	startAsyncGet(client, url, done)
	return done
}

// startTLSOAuthTestServer starts a local TLS server that serves scripted PRM,
// AS metadata, token, registration, and document responses. Requests are
// recorded for assertions; an optional hold pauses a selected request until
// Release. The server is closed by t.Cleanup.
func startTLSOAuthTestServer(t *testing.T, script *oauthScript, holds ...*oauthRequestHold) *oauthTestServer {
	t.Helper()
	if script == nil {
		script = newOAuthScript()
	}
	server := &oauthTestServer{
		script: script,
		t:      t,
		served: make(map[string]int),
	}
	if len(holds) > 0 {
		server.hold = holds[0]
	}
	httpServer := newQuietTLSServer(t, http.HandlerFunc(server.handle))
	server.URL = httpServer.URL
	server.Client = httpServer.Client()
	return server
}

func (s *oauthTestServer) handle(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read request body", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.requests = append(s.requests, oauthRecordedRequest{
		Method:   r.Method,
		Path:     r.URL.Path,
		RawQuery: r.URL.RawQuery,
		Header:   r.Header.Clone(),
		Body:     body,
	})
	held := s.hold != nil && s.hold.claim(r.URL.Path)
	responses := s.script.route(r.URL.Path)
	var response oauthScriptResponse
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
func (s *oauthTestServer) Requests() []oauthRecordedRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

// RequestsAt returns a snapshot of requests received for exact path.
func (s *oauthTestServer) RequestsAt(path string) []oauthRecordedRequest {
	var matched []oauthRecordedRequest
	for _, request := range s.Requests() {
		if request.Path == path {
			matched = append(matched, request)
		}
	}
	return matched
}

// RequestPaths returns the request paths in arrival order.
func (s *oauthTestServer) RequestPaths() []string {
	requests := s.Requests()
	paths := make([]string, len(requests))
	for i, request := range requests {
		paths[i] = request.Path
	}
	return paths
}

// ResetRequests clears the recorded request log.
func (s *oauthTestServer) ResetRequests() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = nil
}

func TestScriptedOAuthServerHeldRequestKeepsReservedResponse(t *testing.T) {
	t.Parallel()

	script := newOAuthScript().handle("/held",
		oauthScriptResponse{JSON: map[string]int{"slot": 1}},
		oauthScriptResponse{JSON: map[string]int{"slot": 2}},
	)
	held := newOAuthRequestHold("/held", 1)
	server := startTLSOAuthTestServer(t, script, held)
	t.Cleanup(held.Release)

	type heldResponse struct {
		status int
		slot   int
		err    error
	}
	fetch := func() heldResponse {
		response, err := server.Client.Get(server.URL + "/held")
		if err != nil {
			return heldResponse{err: err}
		}
		defer response.Body.Close()
		var body struct {
			Slot int `json:"slot"`
		}
		err = json.NewDecoder(response.Body).Decode(&body)
		return heldResponse{status: response.StatusCode, slot: body.Slot, err: err}
	}

	firstResult := make(chan heldResponse, 1)
	go func() {
		firstResult <- fetch()
	}()
	testwait.Receive(t, "the first request to reach the held path", held.Held())
	second := fetch()
	held.Release()
	first := testwait.Receive(t, "the held request to return after release", firstResult)

	if first.err != nil || first.status != http.StatusOK {
		t.Fatalf("held request = %+v, want status %d", first, http.StatusOK)
	}
	if first.slot != 1 {
		t.Fatalf("held request slot = %d, want 1", first.slot)
	}
	if second.err != nil || second.status != http.StatusOK {
		t.Fatalf("concurrent request = %+v, want status %d", second, http.StatusOK)
	}
	if second.slot != 2 {
		t.Fatalf("concurrent request slot = %d, want 2", second.slot)
	}
}
