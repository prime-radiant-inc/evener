package webfetch

import (
	"io"
	"net/http"
	"testing"

	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/llm"
)

// fetchDeps wires a fetch the way a session does: the scripted adapter behind
// a real auxiliary caller, and a cache root private to the test. A non-nil
// transport replaces the HTTP transport so the test can observe each request.
func fetchDeps(t *testing.T, adapter llm.ProviderAdapter, transport http.RoundTripper) Deps {
	t.Helper()
	client := llm.NewClient()
	client.Register(adapter)
	profile := provider.NewOpenAIProfile("test-model")
	var injected *http.Client
	if transport != nil {
		injected = &http.Client{Transport: transport}
	}
	deps := Deps{
		CacheDir:  func() string { return t.TempDir() },
		Client:    func() *http.Client { return injected },
		ToolsOnly: func() bool { return false },
		Profile:   func() *provider.Profile { return profile },
		Complete:  singlecall.New(singlecall.Config{Client: client}).Complete,
	}
	return deps
}

type webFetchTrackingBody struct {
	io.ReadCloser
	closed bool
}

func (b *webFetchTrackingBody) Close() error {
	b.closed = true
	return b.ReadCloser.Close()
}

type webFetchTrackingTransport struct {
	base                       http.RoundTripper
	requests                   []*http.Request
	bodies                     []*webFetchTrackingBody
	firstBodyClosedBeforeRetry bool
}

func (t *webFetchTrackingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if len(t.requests) == 1 && len(t.bodies) == 1 {
		t.firstBodyClosedBeforeRetry = t.bodies[0].closed
	}
	t.requests = append(t.requests, req)
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	body := &webFetchTrackingBody{ReadCloser: resp.Body}
	t.bodies = append(t.bodies, body)
	resp.Body = body
	return resp, nil
}
