package mcpauth

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"slices"
	"strings"
	"testing"
)

func assertChallengesEqual(t *testing.T, got, want []Challenge) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("parsed %d challenges, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i].Scheme != want[i].Scheme {
			t.Fatalf("challenge %d scheme = %q, want %q", i, got[i].Scheme, want[i].Scheme)
		}
		if !maps.Equal(got[i].Params, want[i].Params) {
			t.Fatalf("challenge %d params = %v, want %v", i, got[i].Params, want[i].Params)
		}
	}
}

func TestParseWWWAuthenticate(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		headers      []string
		want         []Challenge
		wantBearer   Challenge
		wantBearerOK bool
	}{
		{
			name:    "single bearer challenge lowercases scheme and parameter names",
			headers: []string{`BEARER Realm="mcp", SCOPE="files:read"`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{"realm": "mcp", "scope": "files:read"}},
			},
			wantBearer:   Challenge{Scheme: "bearer", Params: map[string]string{"realm": "mcp", "scope": "files:read"}},
			wantBearerOK: true,
		},
		{
			name: "multiple headers",
			headers: []string{
				`Basic realm="mcp"`,
				`Bearer resource_metadata="https://as.example.test/rm", scope="files:read"`,
			},
			want: []Challenge{
				{Scheme: "basic", Params: map[string]string{"realm": "mcp"}},
				{Scheme: "bearer", Params: map[string]string{
					"resource_metadata": "https://as.example.test/rm",
					"scope":             "files:read",
				}},
			},
			wantBearer: Challenge{Scheme: "bearer", Params: map[string]string{
				"resource_metadata": "https://as.example.test/rm",
				"scope":             "files:read",
			}},
			wantBearerOK: true,
		},
		{
			name:    "comma separated token68 challenge before bearer",
			headers: []string{`Negotiate YIIB7Q==, Bearer resource_metadata="https://as.example.test/.well-known/oauth-protected-resource", scope="files:read"`},
			want: []Challenge{
				{Scheme: "negotiate", Params: map[string]string{}},
				{Scheme: "bearer", Params: map[string]string{
					"resource_metadata": "https://as.example.test/.well-known/oauth-protected-resource",
					"scope":             "files:read",
				}},
			},
			wantBearer: Challenge{Scheme: "bearer", Params: map[string]string{
				"resource_metadata": "https://as.example.test/.well-known/oauth-protected-resource",
				"scope":             "files:read",
			}},
			wantBearerOK: true,
		},
		{
			name:    "empty quoted values survive",
			headers: []string{`Bearer realm="", scope=""`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{"realm": "", "scope": ""}},
			},
			wantBearer:   Challenge{Scheme: "bearer", Params: map[string]string{"realm": "", "scope": ""}},
			wantBearerOK: true,
		},
		{
			name:    "escaped quote and backslash in quoted value",
			headers: []string{`Bearer error_description="say \"hello\" \\ ok", scope="files:read"`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{
					"error_description": `say "hello" \ ok`,
					"scope":             "files:read",
				}},
			},
			wantBearer: Challenge{Scheme: "bearer", Params: map[string]string{
				"error_description": `say "hello" \ ok`,
				"scope":             "files:read",
			}},
			wantBearerOK: true,
		},
		{
			name:    "escaped backslash before closing quote",
			headers: []string{`Bearer error_description="ends with \\", scope="files:read"`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{
					"error_description": `ends with \`,
					"scope":             "files:read",
				}},
			},
			wantBearer: Challenge{Scheme: "bearer", Params: map[string]string{
				"error_description": `ends with \`,
				"scope":             "files:read",
			}},
			wantBearerOK: true,
		},
		{
			name:    "malformed challenge followed by bearer",
			headers: []string{`Basic =broken, Bearer resource_metadata="https://as.example.test/rm", scope="files:read"`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{
					"resource_metadata": "https://as.example.test/rm",
					"scope":             "files:read",
				}},
			},
			wantBearer: Challenge{Scheme: "bearer", Params: map[string]string{
				"resource_metadata": "https://as.example.test/rm",
				"scope":             "files:read",
			}},
			wantBearerOK: true,
		},
		{
			name:    "unterminated quoted challenge followed by bearer",
			headers: []string{`Basic realm="unterminated, Bearer error=invalid_token`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{"error": "invalid_token"}},
			},
			wantBearer:   Challenge{Scheme: "bearer", Params: map[string]string{"error": "invalid_token"}},
			wantBearerOK: true,
		},
		{
			name:    "unterminated quoted challenge followed by quoted bearer",
			headers: []string{`Basic realm="unterminated, Bearer resource_metadata="https://as.example.test/prm", scope="files:read"`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{
					"resource_metadata": "https://as.example.test/prm",
					"scope":             "files:read",
				}},
			},
			wantBearer: Challenge{Scheme: "bearer", Params: map[string]string{
				"resource_metadata": "https://as.example.test/prm",
				"scope":             "files:read",
			}},
			wantBearerOK: true,
		},
		{
			name:    "unterminated quoted challenge followed by quoted bearer with empty value",
			headers: []string{`Basic realm="unterminated, Bearer realm="", scope="files:read"`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{"realm": "", "scope": "files:read"}},
			},
			wantBearer:   Challenge{Scheme: "bearer", Params: map[string]string{"realm": "", "scope": "files:read"}},
			wantBearerOK: true,
		},
		{
			name:    "unterminated quoted challenge with extra segment before quoted bearer",
			headers: []string{`Basic realm="unterminated, foo, Bearer scope="files:read"`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{"scope": "files:read"}},
			},
			wantBearer:   Challenge{Scheme: "bearer", Params: map[string]string{"scope": "files:read"}},
			wantBearerOK: true,
		},
		{
			name:    "unterminated quoted challenge followed by quoted bearer and another challenge",
			headers: []string{`Basic realm="unterminated, Bearer scope="files:read", Digest realm="mcp"`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{"scope": "files:read"}},
				{Scheme: "digest", Params: map[string]string{"realm": "mcp"}},
			},
			wantBearer:   Challenge{Scheme: "bearer", Params: map[string]string{"scope": "files:read"}},
			wantBearerOK: true,
		},
		{
			name:    "unterminated quoted challenge followed by quoted bearer with escaped quote",
			headers: []string{`Basic realm="unterminated, Bearer error_description="say \"hi\"", scope="files:read"`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{
					"error_description": `say "hi"`,
					"scope":             "files:read",
				}},
			},
			wantBearer: Challenge{Scheme: "bearer", Params: map[string]string{
				"error_description": `say "hi"`,
				"scope":             "files:read",
			}},
			wantBearerOK: true,
		},
		{
			name:    "closed quoted value ending with injected bearer cannot rewind",
			headers: []string{`Basic realm="a, Bearer scope=injected" garbage, Bearer scope="real"`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{"scope": "real"}},
			},
			wantBearer:   Challenge{Scheme: "bearer", Params: map[string]string{"scope": "real"}},
			wantBearerOK: true,
		},
		{
			name:    "malformed parameter cannot rewind into parsed quoted value",
			headers: []string{`Basic realm="a, Bearer scope=injected, foo ", =broken, Bearer scope="real"`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{"scope": "real"}},
			},
			wantBearer:   Challenge{Scheme: "bearer", Params: map[string]string{"scope": "real"}},
			wantBearerOK: true,
		},
		{
			name:    "malformed parameter after quoted value cannot rewind into it",
			headers: []string{`Basic realm="a, Bearer scope=injected, foo " =broken, Bearer scope="real"`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{"scope": "real"}},
			},
			wantBearer:   Challenge{Scheme: "bearer", Params: map[string]string{"scope": "real"}},
			wantBearerOK: true,
		},
		{
			name:    "trailing garbage after quoted value cannot rewind into it",
			headers: []string{`Basic realm="a, Bearer scope=injected, foo " garbage, Bearer scope="real"`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{"scope": "real"}},
			},
			wantBearer:   Challenge{Scheme: "bearer", Params: map[string]string{"scope": "real"}},
			wantBearerOK: true,
		},
		{
			name:    "semicolon junk after quoted value cannot rewind into it",
			headers: []string{`Basic realm="a, Bearer scope=injected, foo "; broken, Bearer scope="real"`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{"scope": "real"}},
			},
			wantBearer:   Challenge{Scheme: "bearer", Params: map[string]string{"scope": "real"}},
			wantBearerOK: true,
		},
		{
			name:    "empty comma elements between parameters",
			headers: []string{`Bearer realm="mcp", , scope="files:read"`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{"realm": "mcp", "scope": "files:read"}},
			},
			wantBearer:   Challenge{Scheme: "bearer", Params: map[string]string{"realm": "mcp", "scope": "files:read"}},
			wantBearerOK: true,
		},
		{
			name:    "empty comma elements between challenges",
			headers: []string{`Bearer realm="mcp", , Basic realm="x"`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{"realm": "mcp"}},
				{Scheme: "basic", Params: map[string]string{"realm": "x"}},
			},
			wantBearer:   Challenge{Scheme: "bearer", Params: map[string]string{"realm": "mcp"}},
			wantBearerOK: true,
		},
		{
			name:    "trailing empty comma elements",
			headers: []string{`Bearer realm="mcp", ,`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{"realm": "mcp"}},
			},
			wantBearer:   Challenge{Scheme: "bearer", Params: map[string]string{"realm": "mcp"}},
			wantBearerOK: true,
		},
		{
			name:    "only non bearer schemes",
			headers: []string{`Negotiate abc==, Basic realm="mcp"`},
			want: []Challenge{
				{Scheme: "negotiate", Params: map[string]string{}},
				{Scheme: "basic", Params: map[string]string{"realm": "mcp"}},
			},
			wantBearerOK: false,
		},
		{
			name:    "bearer followed by non bearer challenge in one header",
			headers: []string{`Bearer scope="files:read", Digest realm="mcp", qop="auth"`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{"scope": "files:read"}},
				{Scheme: "digest", Params: map[string]string{"realm": "mcp", "qop": "auth"}},
			},
			wantBearer:   Challenge{Scheme: "bearer", Params: map[string]string{"scope": "files:read"}},
			wantBearerOK: true,
		},
		{
			name: "two Bearer headers prefers second carrying resource_metadata and scope",
			headers: []string{
				`Bearer realm="proxy"`,
				`Bearer resource_metadata="https://mcp.example.test/.well-known/oauth-protected-resource", scope="files:read"`,
			},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{"realm": "proxy"}},
				{Scheme: "bearer", Params: map[string]string{"resource_metadata": "https://mcp.example.test/.well-known/oauth-protected-resource", "scope": "files:read"}},
			},
			wantBearer:   Challenge{Scheme: "bearer", Params: map[string]string{"resource_metadata": "https://mcp.example.test/.well-known/oauth-protected-resource", "scope": "files:read"}},
			wantBearerOK: true,
		},
		{
			name:    "bare proxy Bearer before scope-only Bearer prefers challenge with scope",
			headers: []string{`Bearer`, `Bearer scope="files:read"`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{}},
				{Scheme: "bearer", Params: map[string]string{"scope": "files:read"}},
			},
			wantBearer:   Challenge{Scheme: "bearer", Params: map[string]string{"scope": "files:read"}},
			wantBearerOK: true,
		},
		{
			name:    "two Bearer headers without resource_metadata or scope falls back to first",
			headers: []string{`Bearer realm="proxy"`, `Bearer error="invalid_token"`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{"realm": "proxy"}},
				{Scheme: "bearer", Params: map[string]string{"error": "invalid_token"}},
			},
			wantBearer:   Challenge{Scheme: "bearer", Params: map[string]string{"realm": "proxy"}},
			wantBearerOK: true,
		},
		{
			name: "first Bearer carrying resource_metadata wins over later Bearer carrying scope",
			headers: []string{
				`Bearer resource_metadata="https://mcp.example.test/prm"`,
				`Bearer scope="files:read"`,
			},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{"resource_metadata": "https://mcp.example.test/prm"}},
				{Scheme: "bearer", Params: map[string]string{"scope": "files:read"}},
			},
			wantBearer:   Challenge{Scheme: "bearer", Params: map[string]string{"resource_metadata": "https://mcp.example.test/prm"}},
			wantBearerOK: true,
		},
		{
			name:         "no headers",
			want:         []Challenge{},
			wantBearerOK: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assertChallengesEqual(t, ParseWWWAuthenticate(tc.headers), tc.want)

			bearer, ok := BearerChallenge(tc.headers)
			if ok != tc.wantBearerOK {
				t.Fatalf("BearerChallenge ok = %v, want %v (challenge %+v)", ok, tc.wantBearerOK, bearer)
			}
			if !ok {
				return
			}
			if bearer.Scheme != tc.wantBearer.Scheme {
				t.Fatalf("BearerChallenge scheme = %q, want %q", bearer.Scheme, tc.wantBearer.Scheme)
			}
			if !maps.Equal(bearer.Params, tc.wantBearer.Params) {
				t.Fatalf("BearerChallenge params = %v, want %v", bearer.Params, tc.wantBearer.Params)
			}
		})
	}
}

func TestInsufficientScopeScopes(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		header     string
		wantScopes []string
		wantOK     bool
	}{
		{
			name:       "403 insufficient scope error",
			header:     `Bearer error="insufficient_scope", scope="a b"`,
			wantScopes: []string{"a", "b"},
			wantOK:     true,
		},
		{
			name:       "403 absent error",
			header:     `Bearer scope="a b"`,
			wantScopes: []string{"a", "b"},
			wantOK:     true,
		},
		{
			name:   "403 different error",
			header: `Bearer error="invalid_token", scope="a b"`,
		},
		{
			name:   "401 challenge",
			header: `Bearer error="invalid_request", scope="files:read"`,
		},
		{
			name:   "missing scope",
			header: `Bearer error="insufficient_scope"`,
		},
		{
			name:   "whitespace only scope",
			header: "Bearer error=\"insufficient_scope\", scope=\" \t \"",
		},
		{
			name:       "split only on whitespace",
			header:     `Bearer error="insufficient_scope", scope="a,b	c"`,
			wantScopes: []string{"a,b", "c"},
			wantOK:     true,
		},
		{
			name:   "only invalid RFC 6749 scope tokens rejected",
			header: `Bearer error="insufficient_scope", scope="bad\"quote bad\\slash"`,
		},
		{
			name:       "invalid and overlong tokens filtered and deduplicated",
			header:     `Bearer error="insufficient_scope", scope="files:read bad\"quote ` + strings.Repeat("x", 129) + ` files:read files:write"`,
			wantScopes: []string{"files:read", "files:write"},
			wantOK:     true,
		},
		{
			name: "scope count capped",
			header: `Bearer error="insufficient_scope", scope="` + func() string {
				var parts []string
				for i := range 40 {
					parts = append(parts, fmt.Sprintf("scope:%02d", i))
				}
				return strings.Join(parts, " ")
			}() + `"`,
			wantScopes: func() []string {
				parts := make([]string, 0, 32)
				for i := range 32 {
					parts = append(parts, fmt.Sprintf("scope:%02d", i))
				}
				return parts
			}(),
			wantOK: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ch, ok := BearerChallenge([]string{tc.header})
			if !ok {
				t.Fatal("BearerChallenge did not return a bearer challenge")
			}
			gotScopes, gotOK := InsufficientScopeScopes(ch)
			if gotOK != tc.wantOK {
				t.Fatalf("InsufficientScopeScopes ok = %v, want %v (scopes %v)", gotOK, tc.wantOK, gotScopes)
			}
			if !slices.Equal(gotScopes, tc.wantScopes) {
				t.Fatalf("InsufficientScopeScopes scopes = %v, want %v", gotScopes, tc.wantScopes)
			}
		})
	}
}

func TestCanonicalEndpoint(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		raw     string
		want    string
		wantErr bool
	}{
		{name: "lowercase scheme and host", raw: "HTTPS://Example.COM/mcp", want: "https://example.com/mcp"},
		{name: "preserve path case", raw: "https://example.com/MCP/Files", want: "https://example.com/MCP/Files"},
		{name: "strip default https port", raw: "https://example.com:443/mcp", want: "https://example.com/mcp"},
		{name: "strip default http port", raw: "http://example.com:80/mcp", want: "http://example.com/mcp"},
		{name: "keep nondefault port", raw: "https://example.com:8443/mcp", want: "https://example.com:8443/mcp"},
		{name: "strip userinfo", raw: "https://user:pass@example.com/mcp", want: "https://example.com/mcp"},
		{name: "strip fragment", raw: "https://example.com/mcp#section", want: "https://example.com/mcp"},
		{name: "strip empty fragment", raw: "https://example.com/mcp#", want: "https://example.com/mcp"},
		{name: "strip userinfo fragment and default port", raw: "HTTPS://user:pass@Example.COM:443/mcp/#frag", want: "https://example.com/mcp/"},
		{name: "empty path omits trailing slash", raw: "https://example.com", want: "https://example.com"},
		{name: "root path trailing slash removed", raw: "https://example.com/", want: "https://example.com"},
		{name: "root path with default port", raw: "https://example.com:443/", want: "https://example.com"},
		{name: "non-root trailing slash preserved", raw: "https://example.com/mcp/", want: "https://example.com/mcp/"},
		{name: "encoded trailing slash preserved", raw: "https://example.com/mcp%2F", want: "https://example.com/mcp%2F"},
		{name: "literal trailing slash preserved after encoded segment", raw: "https://example.com/mcp%2F/", want: "https://example.com/mcp%2F/"},
		{name: "query preserved with empty path", raw: "https://example.com?mode=1", want: "https://example.com?mode=1"},
		{name: "query preserved with root path slash removed", raw: "https://example.com/?mode=1", want: "https://example.com?mode=1"},
		{name: "query preserved with trailing slash", raw: "https://example.com/mcp/?mode=1", want: "https://example.com/mcp/?mode=1"},
		{name: "ipv6 loopback with default port", raw: "http://[::1]:80/mcp", want: "http://[::1]/mcp"},
		{name: "ipv6 loopback with explicit port", raw: "http://[::1]:8080/mcp", want: "http://[::1]:8080/mcp"},
		{name: "ipv6 host lowercased", raw: "HTTP://[2001:DB8::1]:80/MCP", want: "http://[2001:db8::1]/MCP"},
		{name: "localhost lowercased", raw: "http://LOCALHOST:18901/mcp-oauth/callback", want: "http://localhost:18901/mcp-oauth/callback"},
		{name: "invalid ftp scheme", raw: "ftp://example.com/mcp", wantErr: true},
		{name: "invalid ws scheme", raw: "ws://example.com/mcp", wantErr: true},
		{name: "missing scheme", raw: "example.com/mcp", wantErr: true},
		{name: "missing host", raw: "https:///mcp", wantErr: true},
		{name: "relative path", raw: "/mcp", wantErr: true},
		{name: "empty url", raw: "", wantErr: true},
		{name: "leading whitespace", raw: " https://example.com/mcp", wantErr: true},
		{name: "embedded whitespace", raw: "https://example.com/m c p", wantErr: true},
		{name: "invalid port", raw: "https://example.com:notaport/mcp", wantErr: true},
		{name: "invalid escape", raw: "https://example.com/%zz", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := CanonicalEndpoint(tc.raw)
			if (err != nil) != tc.wantErr {
				t.Fatalf("CanonicalEndpoint error = %v, wantErr %v (result %q)", err, tc.wantErr, got)
			}
			if tc.wantErr {
				if got != "" {
					t.Fatalf("CanonicalEndpoint returned %q on error", got)
				}
				return
			}
			if got != tc.want {
				t.Fatalf("CanonicalEndpoint = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDeriveIssuerRedirectURI(t *testing.T) {
	t.Parallel()
	const baseURI = "http://127.0.0.1:18901/mcp-oauth/callback"
	base, err := url.Parse(baseURI)
	if err != nil {
		t.Fatalf("parse base redirect URI: %v", err)
	}

	first, err := DeriveIssuerRedirectURI(baseURI, "https://as-one.example.test")
	if err != nil {
		t.Fatalf("DeriveIssuerRedirectURI first issuer: %v", err)
	}
	second, err := DeriveIssuerRedirectURI(baseURI, "https://as-two.example.test")
	if err != nil {
		t.Fatalf("DeriveIssuerRedirectURI second issuer: %v", err)
	}
	repeated, err := DeriveIssuerRedirectURI(baseURI, "https://as-one.example.test")
	if err != nil {
		t.Fatalf("DeriveIssuerRedirectURI repeated issuer: %v", err)
	}
	if first != repeated {
		t.Fatalf("DeriveIssuerRedirectURI not deterministic: %q != %q", first, repeated)
	}
	if first == second {
		t.Fatalf("different issuers derived the same redirect URI %q", first)
	}

	wantPrefix := strings.TrimRight(base.Path, "/") + "/"
	for _, derived := range []string{first, second} {
		parsed, err := url.Parse(derived)
		if err != nil {
			t.Fatalf("parse derived redirect URI %q: %v", derived, err)
		}
		if parsed.Scheme != base.Scheme || parsed.Host != base.Host {
			t.Fatalf("derived origin = %s://%s, want %s://%s", parsed.Scheme, parsed.Host, base.Scheme, base.Host)
		}
		if !strings.HasPrefix(parsed.Path, wantPrefix) {
			t.Fatalf("derived path = %q, want prefix %q", parsed.Path, wantPrefix)
		}
		segment := strings.TrimPrefix(parsed.Path, wantPrefix)
		if segment == "" || strings.Contains(segment, "/") {
			t.Fatalf("derived path = %q, want one issuer key segment after %q", parsed.Path, wantPrefix)
		}
	}

	acceptedBases := []string{
		baseURI,
		"http://localhost:18901/callback",
		"http://[::1]:18901/callback",
	}
	for _, accepted := range acceptedBases {
		acceptedBase, err := url.Parse(accepted)
		if err != nil {
			t.Fatalf("parse loopback base %q: %v", accepted, err)
		}
		derived, err := DeriveIssuerRedirectURI(accepted, "https://as.example.test")
		if err != nil {
			t.Fatalf("DeriveIssuerRedirectURI(%q) error: %v", accepted, err)
		}
		parsed, err := url.Parse(derived)
		if err != nil {
			t.Fatalf("parse derived redirect URI %q: %v", derived, err)
		}
		if parsed.Scheme != acceptedBase.Scheme || parsed.Host != acceptedBase.Host {
			t.Fatalf("derived origin = %s://%s, want %s://%s", parsed.Scheme, parsed.Host, acceptedBase.Scheme, acceptedBase.Host)
		}
	}

	rejectCases := []struct {
		name   string
		base   string
		issuer string
	}{
		{name: "https non loopback base", base: "https://client.example.test/callback", issuer: "https://as.example.test"},
		{name: "http non loopback base", base: "http://client.example.test/callback", issuer: "https://as.example.test"},
		{name: "loopback prefix host", base: "http://127.0.0.1.example.test/callback", issuer: "https://as.example.test"},
		{name: "non http scheme", base: "ftp://127.0.0.1/callback", issuer: "https://as.example.test"},
		{name: "fragment base", base: "http://127.0.0.1:18901/callback#frag", issuer: "https://as.example.test"},
		{name: "userinfo base", base: "http://user@127.0.0.1:18901/callback", issuer: "https://as.example.test"},
		{name: "missing host", base: "http:///callback", issuer: "https://as.example.test"},
		{name: "invalid url", base: "http://127.0.0.1:18901/%zz", issuer: "https://as.example.test"},
		{name: "empty issuer", base: baseURI, issuer: ""},
	}
	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			derived, err := DeriveIssuerRedirectURI(tc.base, tc.issuer)
			if err == nil {
				t.Fatalf("DeriveIssuerRedirectURI(%q, %q) = %q, want error", tc.base, tc.issuer, derived)
			}
			if derived != "" {
				t.Fatalf("DeriveIssuerRedirectURI returned %q on error", derived)
			}
			if diag := SafeDiagnostic(err); diag == "" {
				t.Fatalf("SafeDiagnostic(DeriveIssuerRedirectURI(%q, %q) err=%v) = empty, want config validation diagnostic", tc.base, tc.issuer, err)
			}
		})
	}

	t.Run("dynamicRedirectURI non-loopback redirect preserves SafeDiagnostic", func(t *testing.T) {
		t.Parallel()
		_, err := dynamicRedirectURI(AuthServerMeta{
			Issuer: "https://as.example.test",
		}, "https://client.example.test/callback")
		authErr, ok := errors.AsType[*AuthError](err)
		if !ok || authErr.Kind != ErrKindConfiguration {
			t.Fatalf("dynamicRedirectURI err = %v, want *AuthError(configuration)", err)
		}
		if diag := SafeDiagnostic(authErr.Err); diag == "" {
			t.Fatalf("SafeDiagnostic(dynamicRedirectURI cause=%v) = empty, want non-empty config validation diagnostic", authErr.Err)
		}
	})
}

func TestAuthError(t *testing.T) {
	t.Parallel()
	cause := errors.New("wrapped cause with secret-token-marker")
	err := &AuthError{
		Kind:     ErrKindInsufficientScope,
		Issuer:   "https://as.example.test",
		Resource: "https://mcp.example.test/mcp",
		Scopes:   []string{"files:read", "files:write"},
		Message:  "additional scopes required",
		Err:      cause,
	}

	wrapped := fmt.Errorf("outer: %w", err)
	var got *AuthError
	if !errors.As(wrapped, &got) {
		t.Fatal("errors.As did not find *AuthError")
	}
	if got.Kind != ErrKindInsufficientScope {
		t.Fatalf("Kind = %q, want %q", got.Kind, ErrKindInsufficientScope)
	}
	if got.Issuer != err.Issuer || got.Resource != err.Resource || got.Message != err.Message {
		t.Fatalf("AuthError fields changed: %+v", got)
	}
	if !slices.Equal(got.Scopes, []string{"files:read", "files:write"}) {
		t.Fatalf("Scopes = %v", got.Scopes)
	}
	if !errors.Is(wrapped, cause) {
		t.Fatal("errors.Is did not reach wrapped Err")
	}
	if err.Error() == "" {
		t.Fatal("Error() returned empty string")
	}
	if strings.Contains(err.Error(), "secret-token-marker") {
		t.Fatalf("Error() leaked wrapped error text: %q", err.Error())
	}
	for _, scope := range []string{"files:read", "files:write"} {
		if !strings.Contains(err.Error(), scope) {
			t.Fatalf("Error() = %q, missing valid scope %q", err.Error(), scope)
		}
	}

	dirtyScopes := &AuthError{
		Kind:     ErrKindInsufficientScope,
		Issuer:   "https://as.example.test",
		Resource: "https://mcp.example.test/mcp",
		Scopes:   []string{"files:read", "bad\nscope", "bad scope", `"quoted"`, "files:read", "files:admin"},
		Message:  "additional scopes required",
	}
	if got := sanitizedErrorScopes(dirtyScopes.Scopes); !slices.Equal(got, []string{"files:read", "files:admin"}) {
		t.Fatalf("sanitizedErrorScopes = %v, want [files:read files:admin]", got)
	}
	gotDirty := dirtyScopes.Error()
	for _, scope := range []string{"files:read", "files:admin"} {
		if !strings.Contains(gotDirty, scope) {
			t.Fatalf("dirtyScopes.Error() = %q, missing valid scope %q", gotDirty, scope)
		}
	}
	if strings.Count(gotDirty, "files:read") != 1 {
		t.Fatalf("dirtyScopes.Error() = %q, expected duplicate valid scope deduplicated", gotDirty)
	}
	for _, forbidden := range []string{"bad\nscope", "bad scope", `"quoted"`} {
		if strings.Contains(gotDirty, forbidden) {
			t.Fatalf("dirtyScopes.Error() = %q leaked invalid scope %q", gotDirty, forbidden)
		}
	}

	urlSecrets := &AuthError{
		Kind:     ErrKindNeedsAuth,
		Issuer:   "https://iss-user:iss-pass@as.example.test/auth?iss_key=iss-secret#iss-frag",
		Resource: "https://res-user:res-pass@mcp.example.test/mcp?api_key=res-secret#res-frag",
		Message:  "authentication required",
	}
	if urlSecrets.Issuer != "https://iss-user:iss-pass@as.example.test/auth?iss_key=iss-secret#iss-frag" ||
		urlSecrets.Resource != "https://res-user:res-pass@mcp.example.test/mcp?api_key=res-secret#res-frag" {
		t.Fatalf("AuthError mutated exact URL fields: %+v", urlSecrets)
	}
	rendered := urlSecrets.Error()
	for _, want := range []string{"https://as.example.test/auth", "https://mcp.example.test/mcp"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("Error() = %q, want sanitized URL %q", rendered, want)
		}
	}
	for _, forbidden := range []string{
		"iss-user", "iss-pass", "iss_key", "iss-secret", "iss-frag",
		"res-user", "res-pass", "api_key", "res-secret", "res-frag",
	} {
		if strings.Contains(rendered, forbidden) {
			t.Fatalf("Error() = %q leaked URL credential part %q", rendered, forbidden)
		}
	}

	unparseable := &AuthError{
		Kind:     ErrKindNeedsAuth,
		Resource: "https://u:p@ss@mcp.example.test:badport/mcp?token=fallback-secret#frag",
		Message:  "authentication required",
	}
	renderedFallback := unparseable.Error()
	for _, forbidden := range []string{"u:", "p@ss", "token", "fallback-secret", "#frag"} {
		if strings.Contains(renderedFallback, forbidden) {
			t.Fatalf("fallback Error() = %q leaked URL part %q", renderedFallback, forbidden)
		}
	}
	if !strings.Contains(renderedFallback, "https://mcp.example.test:badport/mcp") {
		t.Fatalf("fallback Error() = %q, want scrubbed host/path", renderedFallback)
	}

	plain := &AuthError{Kind: ErrKindNeedsAuth}
	if plain.Unwrap() != nil {
		t.Fatalf("Unwrap = %v, want nil", plain.Unwrap())
	}
}

func TestOAuthWarningsSanitizeURLCredentials(t *testing.T) {
	// Not parallel: swaps slog.Default() for structured warning capture.
	var logBuf bytes.Buffer
	previousLog := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logBuf, nil)))
	t.Cleanup(func() { slog.SetDefault(previousLog) })

	secretEndpoint := "https://ep-user:ep-pass@mcp.example.test/mcp?api_key=ep-query-secret#ep-frag"
	secretIssuer := "https://iss-user:iss-pass@as.example.test/issuer?client_key=iss-query-secret#iss-frag"

	warnChallengeCleanup(secretEndpoint, &AuthError{Kind: ErrKindTransient, Message: "lock busy"})
	warnChallengeCleanup(secretEndpoint, errors.New("raw error"))
	warnRecordDurability(TokenRecord{Issuer: secretIssuer, Endpoint: secretEndpoint})
	warnClientDurability(secretIssuer)
	warnChallengeDurability(secretEndpoint)

	canonicalSecretEndpoint := "https://mcp.example.test/mcp?api_key=ep-query-secret"
	store, _ := newStoreTestRoot(t)
	record := TokenRecord{
		Version:          recordVersion,
		Issuer:           "https://as.example.test/issuer",
		Endpoint:         canonicalSecretEndpoint,
		Resource:         canonicalSecretEndpoint,
		TokenEndpoint:    "https://as.example.test/token",
		ClientID:         "client-1",
		AccessToken:      "tok-1",
		SignInID:         "signin-secret-test",
		SignInGeneration: 1,
		State:            TokenStateOK,
	}
	saveStoreTestToken(t, store, record)
	snap, err := store.endpointSnapshotWithOptions(canonicalSecretEndpoint, EndpointKey(canonicalSecretEndpoint), false)
	if err != nil {
		t.Fatalf("endpointSnapshotWithOptions: %v", err)
	}
	auth := NewAuthenticator(store, nil)
	transport := &authenticatingTransport{
		auth:     auth,
		endpoint: canonicalSecretEndpoint,
	}
	cred := credentialFromRecord(record)
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := transport.recordBoundChallengeBestEffort(
		canceledCtx,
		cred,
		snap.otherTokensFP(record.Issuer),
		Challenge{Scheme: "bearer", Params: map[string]string{"scope": "files:read"}},
		true,
		403,
		challengeClearGen{},
		true,
		false,
	); err != nil {
		t.Fatalf("recordBoundChallengeBestEffort returned unexpected error: %v", err)
	}

	logText := logBuf.String()
	lines := strings.Split(strings.TrimSpace(logText), "\n")
	if len(lines) != 6 {
		t.Fatalf("got %d warning log lines, want 6 (all URL-bearing warning sites):\n%s", len(lines), logText)
	}
	for _, want := range []string{"https://mcp.example.test/mcp", "https://as.example.test/issuer"} {
		if !strings.Contains(logText, want) {
			t.Fatalf("warning logs missing sanitized URL %q:\n%s", want, logText)
		}
	}
	for _, forbidden := range []string{
		"ep-user", "ep-pass", "api_key", "ep-query-secret", "ep-frag",
		"iss-user", "iss-pass", "client_key", "iss-query-secret", "iss-frag",
	} {
		if strings.Contains(logText, forbidden) {
			t.Fatalf("warning logs leaked URL credential part %q:\n%s", forbidden, logText)
		}
	}
}
