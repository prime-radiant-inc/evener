package mcp

import (
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"primeradiant.com/evener/agent/internal/mcphttp"
	"primeradiant.com/evener/agent/mcpconfig"
)

// mcphttp.ClientWithHeaders must return a client whose RoundTripper injects the
// configured headers into every request.
func TestHTTPClientWithHeaders_InjectsHeaders(t *testing.T) {
	var gotAuth, gotCustom string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotCustom = r.Header.Get("X-Custom")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := mcphttp.ClientWithHeaders(nil, srv.URL, map[string]string{
		"Authorization": "Bearer tok",
		"X-Custom":      "val",
	})
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()

	if gotAuth != "Bearer tok" {
		t.Errorf("Authorization header = %q, want injected value", gotAuth)
	}
	if gotCustom != "val" {
		t.Errorf("X-Custom header = %q, want injected value", gotCustom)
	}
}

// A sse/http config carrying headers wires the header-injecting client onto the
// transport (the len(cfg.Headers)>0 branch of transportForConfig).
func TestTransportForConfig_WithHeaders(t *testing.T) {
	var requests managerRequestLog
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.record(r, "")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	sse, err := transportForConfigWithEnv(mcpconfig.ServerConfig{
		Type: "sse", URL: srv.URL, Headers: map[string]string{"Authorization": "x"}}, os.Environ)
	if err != nil {
		t.Fatalf("sse with headers: %v", err)
	}
	st, ok := sse.(*mcpsdk.SSEClientTransport)
	if !ok || st.HTTPClient == nil {
		t.Fatalf("sse transport should carry a header-injecting HTTPClient, got %T", sse)
	}
	resp, err := st.HTTPClient.Get(srv.URL)
	if err != nil {
		t.Fatalf("sse GET: %v", err)
	}
	resp.Body.Close()
	snap := requests.snapshot()
	if len(snap) != 1 || snap[0].Authorization != "x" {
		t.Errorf("sse requests = %+v, want one request with Authorization %q", snap, "x")
	}

	httpT, err := transportForConfigWithEnv(mcpconfig.ServerConfig{
		Type: "http", URL: srv.URL, Headers: map[string]string{"Authorization": "x"}}, os.Environ)
	if err != nil {
		t.Fatalf("http with headers: %v", err)
	}
	ht, ok := httpT.(*mcpsdk.StreamableClientTransport)
	if !ok || ht.HTTPClient == nil {
		t.Fatalf("http transport should carry a header-injecting HTTPClient, got %T", httpT)
	}
	resp, err = ht.HTTPClient.Get(srv.URL)
	if err != nil {
		t.Fatalf("http GET: %v", err)
	}
	resp.Body.Close()
	snap = requests.snapshot()
	if len(snap) != 2 || snap[1].Authorization != "x" {
		t.Errorf("http requests = %+v, want second request with Authorization %q", snap, "x")
	}
}
