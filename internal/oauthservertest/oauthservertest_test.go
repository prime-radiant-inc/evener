package oauthservertest

import (
	"net/http"
	"testing"
)

func TestNewTLSClientRejectsCertificateOutsideTestCA(t *testing.T) {
	t.Parallel()
	server := QuietTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	client := NewTLSClient(t)
	response, err := client.Get(server.URL)
	if err == nil {
		_ = response.Body.Close()
		t.Fatal("request to a server whose certificate the test CA did not sign succeeded, want TLS verification error")
	}
}
