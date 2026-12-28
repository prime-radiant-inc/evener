package agenttest

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"testing"
)

// NewTLSClient returns an HTTP client that trusts the certificates of the
// supplied TLS test servers and rejects certificates signed by any other CA.
// It fails the test when a server has no TLS certificate, builds the client
// from a clone of http.DefaultTransport whose TLS config trusts the pool, and
// closes the transport's idle connections at test cleanup.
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
