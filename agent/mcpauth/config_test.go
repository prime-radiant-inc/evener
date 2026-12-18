package mcpauth

import (
	"encoding/hex"
	"testing"
)

func TestValidateConfigShape(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		cfg     *Config
		wantErr bool
	}{
		{name: "nil config", cfg: nil},
		{name: "empty config", cfg: &Config{}},
		{name: "public pre-registered client", cfg: &Config{ClientID: "client-1"}},
		{name: "confidential pre-registered client", cfg: &Config{ClientID: "client-1", ClientSecret: "secret-1"}},
		{name: "client metadata document", cfg: &Config{ClientMetadataURL: "https://client.example.test/client.json"}},
		{name: "client metadata document with redirect and scopes", cfg: &Config{
			ClientMetadataURL: "https://client.example.test/client.json",
			RedirectURI:       DefaultRedirectURI,
			Scopes:            []string{"files:read"},
		}},
		{name: "unexpanded expressions", cfg: &Config{ClientID: "${CLIENT_ID}", ClientSecret: "${CLIENT_SECRET}"}},
		{name: "secret without client id", cfg: &Config{ClientSecret: "secret-1"}, wantErr: true},
		{name: "metadata with client id", cfg: &Config{ClientMetadataURL: "https://client.example.test/client.json", ClientID: "client-1"}, wantErr: true},
		{name: "metadata with secret", cfg: &Config{ClientMetadataURL: "https://client.example.test/client.json", ClientSecret: "secret-1"}, wantErr: true},
		{name: "metadata with client id and secret", cfg: &Config{ClientMetadataURL: "https://client.example.test/client.json", ClientID: "client-1", ClientSecret: "secret-1"}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateConfigShape(tc.cfg)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ValidateConfigShape error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestValidateConfig(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		cfg     *Config
		wantErr bool
	}{
		{name: "nil config", cfg: nil},
		{name: "empty config", cfg: &Config{}},
		{name: "public pre-registered client", cfg: &Config{ClientID: "client-1"}},
		{name: "confidential pre-registered client", cfg: &Config{ClientID: "client-1", ClientSecret: "secret-1"}},
		{name: "default redirect URI", cfg: &Config{RedirectURI: DefaultRedirectURI}},
		{name: "https redirect", cfg: &Config{ClientID: "client-1", RedirectURI: "https://client.example.test/callback"}},
		{name: "loopback ipv4 http redirect", cfg: &Config{RedirectURI: "http://127.0.0.1:18901/mcp-oauth/callback"}},
		{name: "loopback ipv6 http redirect", cfg: &Config{RedirectURI: "http://[::1]:18901/mcp-oauth/callback"}},
		{name: "loopback localhost http redirect", cfg: &Config{RedirectURI: "http://localhost:18901/mcp-oauth/callback"}},
		{name: "loopback http redirect with query", cfg: &Config{RedirectURI: "http://localhost:18901/callback?mode=paste"}},
		{name: "client metadata document with query", cfg: &Config{ClientMetadataURL: "https://client.example.test/client.json?v=1"}},
		{name: "scopes", cfg: &Config{ClientID: "client-1", Scopes: []string{"files:read", "files:write"}}},
		{name: "metadata http scheme", cfg: &Config{ClientMetadataURL: "http://client.example.test/client.json"}, wantErr: true},
		{name: "metadata missing host", cfg: &Config{ClientMetadataURL: "https:///client.json"}, wantErr: true},
		{name: "metadata missing path", cfg: &Config{ClientMetadataURL: "https://client.example.test"}, wantErr: true},
		{name: "metadata single dot segment", cfg: &Config{ClientMetadataURL: "https://client.example.test/./client.json"}, wantErr: true},
		{name: "metadata double dot segment", cfg: &Config{ClientMetadataURL: "https://client.example.test/a/../client.json"}, wantErr: true},
		{name: "metadata encoded double dot segment", cfg: &Config{ClientMetadataURL: "https://client.example.test/a/%2e%2e/client.json"}, wantErr: true},
		{name: "metadata fragment", cfg: &Config{ClientMetadataURL: "https://client.example.test/client.json#section"}, wantErr: true},
		{name: "metadata bare fragment", cfg: &Config{ClientMetadataURL: "https://client.example.test/client.json#"}, wantErr: true},
		{name: "metadata userinfo", cfg: &Config{ClientMetadataURL: "https://user:pass@client.example.test/client.json"}, wantErr: true},
		{name: "metadata username only", cfg: &Config{ClientMetadataURL: "https://user@client.example.test/client.json"}, wantErr: true},
		{name: "metadata leading whitespace", cfg: &Config{ClientMetadataURL: " https://client.example.test/client.json"}, wantErr: true},
		{name: "metadata trailing whitespace", cfg: &Config{ClientMetadataURL: "https://client.example.test/client.json "}, wantErr: true},
		{name: "metadata embedded space", cfg: &Config{ClientMetadataURL: "https://client.example.test/client file.json"}, wantErr: true},
		{name: "metadata invalid url", cfg: &Config{ClientMetadataURL: "https://client.example.test/%zz"}, wantErr: true},
		{name: "non-loopback http redirect", cfg: &Config{RedirectURI: "http://client.example.test/callback"}, wantErr: true},
		{name: "loopback prefix host redirect", cfg: &Config{RedirectURI: "http://127.0.0.1.example.test/callback"}, wantErr: true},
		{name: "https redirect fragment", cfg: &Config{RedirectURI: "https://client.example.test/callback#frag"}, wantErr: true},
		{name: "https redirect userinfo", cfg: &Config{RedirectURI: "https://user:pass@client.example.test/callback"}, wantErr: true},
		{name: "redirect unsupported scheme", cfg: &Config{RedirectURI: "ftp://127.0.0.1/callback"}, wantErr: true},
		{name: "redirect relative", cfg: &Config{RedirectURI: "/callback"}, wantErr: true},
		{name: "redirect leading whitespace", cfg: &Config{RedirectURI: " http://localhost:18901/callback"}, wantErr: true},
		{name: "redirect embedded space", cfg: &Config{RedirectURI: "https://client.example.test/call back"}, wantErr: true},
		{name: "redirect loopback embedded space", cfg: &Config{RedirectURI: "http://localhost:18901/call back"}, wantErr: true},
		{name: "redirect invalid url", cfg: &Config{RedirectURI: "http://localhost:18901/%zz"}, wantErr: true},
		{name: "empty scope", cfg: &Config{ClientID: "client-1", Scopes: []string{"files:read", ""}}, wantErr: true},
		{name: "whitespace scope", cfg: &Config{ClientID: "client-1", Scopes: []string{"   "}}, wantErr: true},
		{name: "untrimmed scope", cfg: &Config{ClientID: "client-1", Scopes: []string{" files:read"}}, wantErr: true},
		{name: "scope with embedded space", cfg: &Config{ClientID: "client-1", Scopes: []string{"files:read files:write"}}, wantErr: true},
		{name: "scope with newline", cfg: &Config{ClientID: "client-1", Scopes: []string{"files:read\nfiles:write"}}, wantErr: true},
		{name: "scope with tab", cfg: &Config{ClientID: "client-1", Scopes: []string{"files:read\tfiles:write"}}, wantErr: true},
		{name: "scope with invalid token char", cfg: &Config{ClientID: "client-1", Scopes: []string{`files:"read"`}}, wantErr: true},
		{name: "blank client id", cfg: &Config{ClientID: "   "}, wantErr: true},
		{name: "blank client secret", cfg: &Config{ClientID: "client-1", ClientSecret: "   "}, wantErr: true},
		{name: "secret without client id", cfg: &Config{ClientSecret: "secret-1"}, wantErr: true},
		{name: "metadata with client id", cfg: &Config{ClientMetadataURL: "https://client.example.test/client.json", ClientID: "client-1"}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateConfig(tc.cfg)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ValidateConfig error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestEndpointFingerprint(t *testing.T) {
	t.Parallel()
	const endpoint = "https://mcp.example.test/mcp"
	base := &Config{
		ClientID:     "client-1",
		ClientSecret: "secret-1",
		RedirectURI:  "https://client.example.test/callback",
		Scopes:       []string{"files:write", "files:read"},
	}
	fp := EndpointFingerprint(endpoint, base)
	if len(fp) != 64 {
		t.Fatalf("fingerprint length = %d, want 64", len(fp))
	}
	if _, err := hex.DecodeString(fp); err != nil {
		t.Fatalf("fingerprint is not hex: %v", err)
	}

	sameScopesOtherOrderSecret := &Config{
		ClientID:     "client-1",
		ClientSecret: "secret-2",
		RedirectURI:  "https://client.example.test/callback",
		Scopes:       []string{"files:read", "files:write"},
	}
	if got := EndpointFingerprint(endpoint, sameScopesOtherOrderSecret); got != fp {
		t.Fatal("fingerprint changed on clientSecret change or scope order")
	}
	if got, want := EndpointFingerprint(endpoint, nil), EndpointFingerprint(endpoint, &Config{}); got != want {
		t.Fatal("nil config fingerprint differs from empty config fingerprint")
	}

	variants := []struct {
		name     string
		endpoint string
		cfg      *Config
	}{
		{name: "canonical endpoint", endpoint: "https://other.example.test/mcp", cfg: base},
		{name: "client id", endpoint: endpoint, cfg: &Config{ClientID: "client-2", RedirectURI: base.RedirectURI, Scopes: base.Scopes}},
		{name: "client metadata url", endpoint: endpoint, cfg: &Config{ClientMetadataURL: "https://client.example.test/client.json", RedirectURI: base.RedirectURI, Scopes: base.Scopes}},
		{name: "redirect uri", endpoint: endpoint, cfg: &Config{ClientID: base.ClientID, RedirectURI: "https://client.example.test/other", Scopes: base.Scopes}},
		{name: "scopes", endpoint: endpoint, cfg: &Config{ClientID: base.ClientID, RedirectURI: base.RedirectURI, Scopes: []string{"files:read"}}},
	}
	for _, tc := range variants {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := EndpointFingerprint(tc.endpoint, tc.cfg); got == fp {
				t.Fatalf("fingerprint did not change with %s", tc.name)
			}
		})
	}

	scopes := []string{"files:write", "files:read"}
	EndpointFingerprint(endpoint, &Config{ClientID: "client-1", Scopes: scopes})
	if scopes[0] != "files:write" || scopes[1] != "files:read" {
		t.Fatalf("EndpointFingerprint reordered caller scopes: %v", scopes)
	}
}
