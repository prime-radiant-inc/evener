package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

// The PWA manifest must carry the auth token in its start_url so that a
// home-screen launch — which on iOS gets its own cookie jar, separate from the
// browser that authorized the hub — authenticates itself instead of landing on
// the 401 auth wall. The manifest endpoint is auth-gated, so only an already
// authorized browser can read that token.
func TestWeb_Manifest_CarriesAuthTokenInStartURL(t *testing.T) {
	const token = "test-token-abc123"
	web := newTestWebServerWithConfig(t, hubcore.WebConfig{AuthToken: token, Past: hubcore.NewPastIndex("")})

	// Unauthorized fetch is rejected — the token must not leak to anonymous clients.
	anon := httptest.NewRequest(http.MethodGet, "/manifest.webmanifest", nil)
	anonRec := httptest.NewRecorder()
	web.Handler().ServeHTTP(anonRec, anon)
	if anonRec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous manifest fetch: status %d, want 401", anonRec.Code)
	}

	// The derived cookie is only a human signal: it must not read the manifest
	// or its token-bearing start_url on its own.
	authReq := httptest.NewRequest(http.MethodGet, "/auth/"+token, nil)
	authReq.Header.Set("Accept", "text/html")
	authReq.Header.Set("Sec-Fetch-Dest", "document")
	authRec := httptest.NewRecorder()
	web.Handler().ServeHTTP(authRec, authReq)
	if authRec.Code != http.StatusFound {
		t.Fatalf("browser sign-in: code = %d, want 302", authRec.Code)
	}
	cookies := authRec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("browser sign-in set %d cookies, want 1", len(cookies))
	}
	cookieReq := httptest.NewRequest(http.MethodGet, "/manifest.webmanifest", nil)
	for _, c := range cookies {
		cookieReq.AddCookie(c)
	}
	cookieRec := httptest.NewRecorder()
	web.Handler().ServeHTTP(cookieRec, cookieReq)
	if cookieRec.Code != http.StatusUnauthorized {
		t.Fatalf("cookie-only manifest fetch: status %d, want 401", cookieRec.Code)
	}
	if strings.Contains(cookieRec.Body.String(), token) {
		t.Fatal("cookie-only manifest response contains the credential")
	}
	cookieReq.Header.Set("Authorization", "Bearer "+token)
	cookieRec = httptest.NewRecorder()
	web.Handler().ServeHTTP(cookieRec, cookieReq)
	if cookieRec.Code != http.StatusOK {
		t.Fatalf("cookie plus bearer manifest fetch: status %d, want 200", cookieRec.Code)
	}

	// The SPA's manifest link carries the origin-scoped token as a query
	// credential (frontend/src/main.tsx), so the same real handler serves it.
	queryReq := httptest.NewRequest(http.MethodGet, "/manifest.webmanifest?token="+token, nil)
	queryRec := httptest.NewRecorder()
	web.Handler().ServeHTTP(queryRec, queryReq)
	if queryRec.Code != http.StatusOK {
		t.Fatalf("query-token manifest fetch: status %d, want 200", queryRec.Code)
	}
	if !strings.Contains(queryRec.Body.String(), token) {
		t.Fatal("query-token manifest response is missing the start_url credential")
	}

	// Authorized fetch returns the manifest with the token baked into start_url.
	req := httptest.NewRequest(http.MethodGet, "/manifest.webmanifest", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	web.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("manifest status: %d, body=%q", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/manifest+json") {
		t.Errorf("manifest content-type: %q, want application/manifest+json", ct)
	}

	var m struct {
		Name     string `json:"name"`
		StartURL string `json:"start_url"`
		Scope    string `json:"scope"`
		Display  string `json:"display"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("manifest is not valid JSON: %v\nbody=%q", err, rec.Body.String())
	}
	if m.Name == "" || m.Scope != "/" || m.Display != "standalone" {
		t.Errorf("manifest lost its base fields: %+v", m)
	}
	if !strings.HasPrefix(m.StartURL, "/auth/") {
		t.Fatalf("start_url should self-authenticate via /auth/<token>, got %q", m.StartURL)
	}
	if !strings.Contains(m.StartURL, token) {
		t.Errorf("start_url missing the auth token: %q", m.StartURL)
	}
	if !strings.Contains(m.StartURL, "next=") {
		t.Errorf("start_url should redirect into the app after auth: %q", m.StartURL)
	}
}

// With the guard disabled (empty token, e.g. tests / loopback dev), the
// manifest still serves and just points start_url at the app root.
func TestWeb_Manifest_NoTokenServesPlainStartURL(t *testing.T) {
	web := newTestWebServerWithConfig(t, hubcore.WebConfig{Past: hubcore.NewPastIndex("")})
	req := httptest.NewRequest(http.MethodGet, "/manifest.webmanifest", nil)
	rec := httptest.NewRecorder()
	web.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("manifest status: %d", rec.Code)
	}
	var m struct {
		StartURL string `json:"start_url"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("manifest is not valid JSON: %v", err)
	}
	if m.StartURL != "/" {
		t.Errorf("start_url without a token should be \"/\", got %q", m.StartURL)
	}
}
