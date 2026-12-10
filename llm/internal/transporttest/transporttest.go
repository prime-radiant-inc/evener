// Package transporttest holds the HTTP seam fixtures shared by the llm
// module's wire tests: a RoundTripper adapter, an always-failing reader, a
// server that fails a test on any request, and the api-log attempt sink the
// wire tests read their recordings from.
package transporttest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"primeradiant.com/evener/llm/apilog"
)

// RoundTripFunc adapts a function to http.RoundTripper. It closes a non-nil
// request body after the function returns, as the RoundTripper contract
// requires.
type RoundTripFunc func(*http.Request) (*http.Response, error)

func (f RoundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.Body != nil {
		defer request.Body.Close() //nolint:errcheck // Test transport honors the RoundTripper request-body contract.
	}
	return f(request)
}

// NoHTTPServer starts a server that fails the test the moment any request
// reaches it, so a test proving an error is returned before the wire cannot
// silently start doing network I/O.
func NoHTTPServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("no HTTP exchange was expected: the error must short-circuit the call")
	}))
	t.Cleanup(srv.Close)
	return srv
}

// CaptureSink collects the api-log attempt records a call emits: the test
// double for llm's APIAttemptSink. Settlements are accepted and dropped -
// none of the wire tests read them.
type CaptureSink struct {
	mu       sync.Mutex
	attempts []apilog.APIAttemptRecord
}

func (s *CaptureSink) AppendAttempt(_ context.Context, r apilog.APIAttemptRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.attempts = append(s.attempts, r)
	return nil
}

func (*CaptureSink) AppendSettlement(context.Context, apilog.APIAttemptGroupSettlement) error {
	return nil
}

// Records returns a copy of the attempts appended so far. Every read goes
// through it: the producer appends from its own goroutine, so an unguarded
// read is only accidentally safe.
func (s *CaptureSink) Records() []apilog.APIAttemptRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]apilog.APIAttemptRecord(nil), s.attempts...)
}

// Families projects the captured attempts' request endpoint families - the
// one routing summary every provider wire test asserts on.
func (s *CaptureSink) Families() []string {
	records := s.Records()
	out := make([]string, 0, len(records))
	for _, a := range records {
		out = append(out, a.Request.EndpointFamily)
	}
	return out
}
