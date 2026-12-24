package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

// manifestStartURL reads the manifest with the given headers and returns the
// start_url an installed app would keep.
func manifestStartURL(t *testing.T, hub http.Handler, headers http.Header) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/manifest.webmanifest", nil)
	req.Header = headers
	rec := httptest.NewRecorder()
	hub.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("manifest status: %d, body=%q", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/manifest+json") {
		t.Errorf("manifest content-type: %q, want application/manifest+json", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("manifest Cache-Control = %q, want no-store", cc)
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
	return m.StartURL
}

// openSignInLink opens a sign-in link in a browser holding the given cookies
// and returns the one cookie the hub sets.
func openSignInLink(t *testing.T, hub http.Handler, link string, cookies ...*http.Cookie) *http.Cookie {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, link, nil)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	hub.ServeHTTP(rec, req)
	set := rec.Result().Cookies()
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/" || len(set) != 1 {
		t.Fatalf("sign-in link: status %d to %q with %d cookies, want 302 to / with 1", rec.Code, rec.Header().Get("Location"), len(set))
	}
	return set[0]
}

// A home-screen launch on iOS has its own cookie jar, separate from the
// browser that installed the app, so start_url must sign it in by itself. It
// does so with the installing browser's own secret, never the hub token.
func TestWeb_Manifest_StartURLJoinsTheRequestingBrowsersSession(t *testing.T) {
	const token = "test-token-abc123"
	hub := newTestWebServerWithConfig(t, hubcore.WebConfig{AuthToken: token, Past: hubcore.NewPastIndex("")}).Handler()

	anon := httptest.NewRecorder()
	hub.ServeHTTP(anon, httptest.NewRequest(http.MethodGet, "/manifest.webmanifest", nil))
	if anon.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous manifest fetch: status %d, want 401", anon.Code)
	}

	signedIn := openSignInLink(t, hub, "/auth/"+token)
	holdingToken := &http.Cookie{Name: signedIn.Name, Value: token}
	for name, cookie := range map[string]*http.Cookie{"own secret": signedIn, "cookie still holding the hub token": holdingToken} {
		t.Run(name, func(t *testing.T) {
			startURL := manifestStartURL(t, hub, http.Header{"Cookie": {cookie.String()}})
			if strings.Contains(startURL, token) {
				t.Fatal("start_url hands a browser the hub token")
			}
			app := openSignInLink(t, hub, startURL)
			if app.Value == token || (cookie == signedIn && app.Value != signedIn.Value) {
				t.Fatal("the installed app did not join the browser's session")
			}
			if again := openSignInLink(t, hub, startURL, app); again.Value != app.Value {
				t.Error("a relaunch changed the installed app's session")
			}
			if got := manifestStartURL(t, hub, http.Header{"Cookie": {app.String()}}); got != startURL {
				t.Error("the installed app is offered a different link than it was installed with")
			}
		})
	}
}

// Browsers identify an installed app by the manifest's id, or by start_url when
// there is none. start_url differs per browser session, so the id must not.
func TestWeb_Manifest_AppIdentityIsTheSameForEverySession(t *testing.T) {
	const token = "test-token-abc123"
	guarded := newTestWebServerWithConfig(t, hubcore.WebConfig{AuthToken: token, Past: hubcore.NewPastIndex("")}).Handler()
	open := newTestWebServerWithConfig(t, hubcore.WebConfig{Past: hubcore.NewPastIndex("")}).Handler()
	first := openSignInLink(t, guarded, "/auth/"+token)
	second := openSignInLink(t, guarded, "/auth/"+token)
	if first.Value == second.Value {
		t.Fatal("two sign-ins shared one session")
	}
	for name, tc := range map[string]struct {
		hub     http.Handler
		headers http.Header
	}{
		"first session":  {guarded, http.Header{"Cookie": {first.String()}}},
		"second session": {guarded, http.Header{"Cookie": {second.String()}}},
		"bearer client":  {guarded, http.Header{"Authorization": {"Bearer " + token}}},
		"guard disabled": {open, http.Header{}},
	} {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/manifest.webmanifest", nil)
			req.Header = tc.headers
			rec := httptest.NewRecorder()
			tc.hub.ServeHTTP(rec, req)
			var m struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
				t.Fatalf("manifest is not valid JSON: %v", err)
			}
			if m.ID != "/" {
				t.Fatal("the installed app's identity is not the hub's root")
			}
		})
	}
}

// A bearer client already holds the hub token, and the native app builds its
// direct sign-in link from this manifest. It gets back what it presented.
func TestWeb_Manifest_BearerClientGetsAWorkingLink(t *testing.T) {
	const token = "test-token-abc123"
	hub := newTestWebServerWithConfig(t, hubcore.WebConfig{AuthToken: token, Past: hubcore.NewPastIndex("")}).Handler()
	startURL := manifestStartURL(t, hub, http.Header{"Authorization": {"Bearer " + token}})
	if startURL != "/auth/"+token+"?next=%2F" {
		t.Fatal("a bearer client's link does not carry the credential it presented")
	}
	if cookie := openSignInLink(t, hub, startURL); cookie.Value == token {
		t.Fatal("the browser cookie holds the hub token")
	}
}

// With the guard disabled (empty token, e.g. tests / loopback dev), the
// manifest still serves and just points start_url at the app root.
func TestWeb_Manifest_NoTokenServesPlainStartURL(t *testing.T) {
	web := newTestWebServerWithConfig(t, hubcore.WebConfig{Past: hubcore.NewPastIndex("")})
	req := httptest.NewRequest(http.MethodGet, "/manifest.webmanifest", nil)
	req.Header.Set("Authorization", "Bearer unchecked") // /auth would refuse it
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
