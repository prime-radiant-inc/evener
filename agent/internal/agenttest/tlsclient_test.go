package agenttest

import (
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"testing"
)

func quietTLSServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(handler)
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

func TestNewTLSClientTrustsGivenServersAndRejectsOthers(t *testing.T) {
	t.Parallel()
	noContent := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	trusted := quietTLSServer(t, noContent)
	untrusted := quietTLSServer(t, noContent)

	client := NewTLSClient(t, trusted)
	response, err := client.Get(trusted.URL)
	if err != nil {
		t.Fatalf("GET trusted server: %v", err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("trusted server status = %d, want %d", response.StatusCode, http.StatusNoContent)
	}

	response, err = NewTLSClient(t).Get(untrusted.URL)
	if err == nil {
		_ = response.Body.Close()
		t.Fatal("GET server whose certificate was not given succeeded, want TLS verification error")
	}
}
