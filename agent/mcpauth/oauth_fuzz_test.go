package mcpauth

import "testing"

// FuzzOAuthParsing drives the package's untrusted-input parsers: Bearer
// challenge headers, authorization redirects, and CIMD URLs. It is purely
// syntactic and never touches the network or credential store.
//
// Oracles:
//   - parsing arbitrary headers or redirects never panics;
//   - challenge scope parsing returns only sanitized, non-empty scope names;
//   - every parsed Bearer challenge is structurally queryable.
func FuzzOAuthParsing(f *testing.F) {
	f.Add(
		`Bearer resource_metadata="https://example.test/prm", scope="files:read"`,
		DefaultRedirectURI+"?code=abc&state=xyz&iss=https%3A%2F%2Fissuer.example.test",
	)
	f.Add(
		`Basic realm="proxy", Bearer error="insufficient_scope", scope="files:write"`,
		DefaultRedirectURI+"?error=access_denied&state=xyz",
	)
	f.Add(`Bearer realm="a\\\"b", scope="  "`, DefaultRedirectURI+"?iss=&state=x")
	f.Add("", "")

	f.Fuzz(func(t *testing.T, header, redirect string) {
		_ = ValidateCIMDURL(header)
		challenges := ParseWWWAuthenticate([]string{header})
		for _, challenge := range challenges {
			_ = challenge.Params["resource_metadata"]
			for _, scope := range challengeScopes(challenge, true) {
				if scope == "" {
					t.Fatalf("challengeScopes returned an empty scope")
				}
			}
		}
		if challenge, ok := BearerChallenge([]string{header}); ok && challenge.Scheme == "" {
			t.Fatalf("BearerChallenge returned an empty scheme")
		}
		_, _, _ = insufficientScopeChallenge([]string{header})
		_, _ = ParseAuthorizationRedirect(redirect, DefaultRedirectURI)
	})
}
