package mcpauth

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

// oauthScriptResponse describes one scripted response from an oauthTestServer.
// Status defaults to 200. JSON is marshaled as the response body when non-nil;
// otherwise Body is written verbatim. The {{base}} placeholder in both JSON and
// raw bodies expands to the test server's base URL.
type oauthScriptResponse struct {
	Status  int
	JSON    any
	Body    string
	Headers map[string]string
}

// oauthScript maps exact request paths to scripted responses. Responses for a
// path are consumed in order and the last response repeats. Unscripted paths
// return 404. Build scripts with newOAuthScript and handle/handleJSON.
type oauthScript struct {
	routes map[string][]oauthScriptResponse
}

func newOAuthScript() *oauthScript {
	return &oauthScript{routes: make(map[string][]oauthScriptResponse)}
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
}

// startTLSOAuthTestServer starts a local TLS server that serves scripted PRM,
// AS metadata, token, registration, and document responses. Requests are
// recorded for assertions. The server is closed by t.Cleanup.
func startTLSOAuthTestServer(t *testing.T, script *oauthScript) *oauthTestServer {
	t.Helper()
	if script == nil {
		script = newOAuthScript()
	}
	server := &oauthTestServer{
		script: script,
		t:      t,
		served: make(map[string]int),
	}
	httpServer := httptest.NewTLSServer(http.HandlerFunc(server.handle))
	server.URL = httpServer.URL
	server.Client = httpServer.Client()
	t.Cleanup(httpServer.Close)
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

	if len(responses) == 0 {
		http.NotFound(w, r)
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
