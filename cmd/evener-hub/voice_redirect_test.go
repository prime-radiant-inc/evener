package hub

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A voice connection carries the same provider credentials as a model request,
// so it follows redirects under the same rule.
func TestVoiceProviderRedirects(t *testing.T) {
	const bearer, gatewayKey = "Bearer key-secret", "gw-secret"
	for _, tc := range []struct {
		name             string
		fromTLS, toTLS   bool
		sameHost         bool
		reached          bool
		wantAuth, wantGW string
	}{
		{name: "https to http", fromTLS: true},
		{name: "https to another https port", fromTLS: true, toTLS: true, reached: true},
		{name: "https on one host", fromTLS: true, sameHost: true, reached: true, wantAuth: bearer, wantGW: gatewayKey},
		{name: "http on one host", sameHost: true, reached: true, wantAuth: bearer, wantGW: gatewayKey},
		{name: "http upgrade to https on another port", toTLS: true, reached: true, wantAuth: bearer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var received http.Header
			target := func(w http.ResponseWriter, r *http.Request) {
				received = r.Header.Clone()
				w.WriteHeader(http.StatusTeapot)
			}
			start := func(tls bool, h http.HandlerFunc) *httptest.Server {
				server := httptest.NewUnstartedServer(h)
				if tls {
					server.StartTLS()
				} else {
					server.Start()
				}
				t.Cleanup(server.Close)
				return server
			}
			destination := ""
			if !tc.sameHost {
				destination = start(tc.toTLS, target).URL
			}
			gateway := start(tc.fromTLS, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/target" {
					target(w, r)
					return
				}
				http.Redirect(w, r, destination+"/target", http.StatusTemporaryRedirect)
			})

			config := filepath.Join(t.TempDir(), "providers.toml")
			if err := os.WriteFile(config, []byte(`[providers.gateway]
base = "openai-compatible"
base_url = "`+gateway.URL+`/v1"
api_key = "key-secret"

[providers.gateway.credential_headers]
X-Gateway-Key = "gw-secret"
`), 0o600); err != nil {
				t.Fatal(err)
			}
			web := &WebServer{auth: newTestAuthController(t, t.TempDir(), t.TempDir(), config)}
			endpoint, header, client, err := web.voiceProvider(t.Context(), "gateway")
			if err != nil {
				t.Fatal(err)
			}
			if header.Get("Authorization") != bearer || header.Get("X-Gateway-Key") != gatewayKey {
				t.Fatal("the resolved provider credentials are missing from the voice request")
			}
			// Every httptest TLS server shares one certificate; trust it.
			trusting := httptest.NewTLSServer(nil)
			t.Cleanup(trusting.Close)
			client.Transport = trusting.Client().Transport

			// The target answers no handshake, so the connection always fails.
			if _, err := OpenVoiceRealtime(t.Context(), t.Context(), VoiceRealtimeConfig{
				Endpoint: "ws" + strings.TrimPrefix(endpoint, "http"), Header: header, HTTPClient: client, Model: "m", Voice: "marin",
			}); err == nil {
				t.Fatal("voice connected to a server that refuses the handshake")
			}
			if (received != nil) != tc.reached {
				t.Fatalf("redirect target reached = %t, want %t", received != nil, tc.reached)
			}
			if got := received.Get("Authorization"); got != tc.wantAuth {
				t.Errorf("Authorization = %q, want %q", got, tc.wantAuth)
			}
			if got := received.Get("X-Gateway-Key"); got != tc.wantGW {
				t.Errorf("X-Gateway-Key = %q, want %q", got, tc.wantGW)
			}
		})
	}
}
