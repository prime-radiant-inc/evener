package hubedge

import (
	"errors"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/cmd/evener-hub/internal/hubtest"
)

type errorReader struct{ err error }

func (r errorReader) Read([]byte) (int, error) { return 0, r.err }

func checkLoadOrCreateAuthToken_RandomError(t *testing.T) {
	want := errors.New("random failed")
	_, err := loadOrCreateAuthToken(t.TempDir(), errorReader{err: want})
	if !errors.Is(err, want) {
		t.Fatalf("loadOrCreateAuthToken error = %v, want %v", err, want)
	}
}

func okHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
}

func TestAuthGuard_QueryCredentialHeadScoping(t *testing.T) {
	h := AuthGuard("secret")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.WriteHeader(http.StatusOK)
	}))
	cases := []struct {
		name   string
		method string
		target string
		want   int
	}{
		{name: "GET download", method: http.MethodGet, target: "/doc/file?format=download&token=secret", want: http.StatusOK},
		{name: "HEAD download", method: http.MethodHead, target: "/doc/file?format=download&token=secret", want: http.StatusOK},
		{name: "HEAD raw", method: http.MethodHead, target: "/doc/file?format=raw&token=secret", want: http.StatusUnauthorized},
		{name: "HEAD other data", method: http.MethodHead, target: "/api/debug/subscriptions?token=secret", want: http.StatusUnauthorized},
		{name: "HEAD websocket", method: http.MethodHead, target: "/rpc?token=secret", want: http.StatusUnauthorized},
		{name: "HEAD invalid credential", method: http.MethodHead, target: "/doc/file?format=download&token=wrong", want: http.StatusUnauthorized},
		{name: "HEAD missing credential", method: http.MethodHead, target: "/doc/file?format=download", want: http.StatusUnauthorized},
		{name: "HEAD public shell", method: http.MethodHead, target: "/", want: http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.target, nil))
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d", rec.Code, tc.want)
			}
			if tc.want == http.StatusOK && strings.HasPrefix(tc.target, "/doc/file") {
				if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
					t.Fatalf("Cache-Control = %q, want no-store", cc)
				}
			}
		})
	}
}

// authCookieForTest drives the non-browser /auth flow, which is the only
// place the hub still issues its capability cookie.
func authCookieForTest(t *testing.T) *http.Cookie {
	t.Helper()
	rec := httptest.NewRecorder()
	HandleAuth("secret")(rec, httptest.NewRequest(http.MethodGet, "/auth/secret", nil))
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("non-browser /auth cookies = %+v, want exactly one", cookies)
	}
	return cookies[0]
}

func checkLoadOrCreateAuthToken_PersistsAndReloads(t *testing.T) {
	root := t.TempDir()
	a, err := LoadOrCreateAuthToken(root)
	if err != nil {
		t.Fatalf("LoadOrCreateAuthToken: %v", err)
	}
	if len(a) < 43 {
		t.Errorf("token too short: %q", a)
	}
	info, err := os.Stat(filepath.Join(root, TokenFileName))
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	hubtest.AssertFileMode0600(t, info, "the auth token")
	b, err := LoadOrCreateAuthToken(root)
	if err != nil {
		t.Fatalf("LoadOrCreateAuthToken reload: %v", err)
	}
	if a != b {
		t.Errorf("token not stable: %q vs %q", a, b)
	}
}

// Two hubs on one host keep distinct derived cookies, so the later hub's
// sign-in does not overwrite the earlier hub's human signal. The cookies are
// signals only: neither one authenticates a data route on its own.
func checkAuthGuard_SameHostHubsKeepDistinctDerivedCookies(t *testing.T) {
	// The browser stores one cookie per (host, path, name); a later Set-Cookie
	// with the same name replaces the earlier one. A map keyed by name models
	// exactly that.
	jar := map[string]*http.Cookie{}
	authorize := func(token string) {
		rec := httptest.NewRecorder()
		HandleAuth(token)(rec, httptest.NewRequest(http.MethodGet, "/auth/"+token, nil))
		for _, c := range rec.Result().Cookies() {
			jar[c.Name] = c
		}
	}
	authorize("token-hub-A")
	authorize("token-hub-B")
	if len(jar) != 2 {
		t.Fatalf("jar has %d cookies, want one per hub", len(jar))
	}
	for _, token := range []string{"token-hub-A", "token-hub-B"} {
		c, ok := jar[cookieName(token)]
		if !ok {
			t.Fatalf("missing derived cookie for %s", token)
		}
		if !CookieCredentialValid(c.Value, token) {
			t.Fatalf("cookie for %s is not its derived credential", token)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/api/debug/subscriptions", nil)
	for _, c := range jar {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	AuthGuard("token-hub-A")(okHandler()).ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("cookie-only data request: code = %d, want 401", rec.Code)
	}
}

// The per-hub cookie name must depend on the hub's token, so two hubs sharing
// a host never collide on a single shared cookie slot.
func checkCookieName_DistinctPerToken(t *testing.T) {
	a := cookieName("token-hub-A")
	b := cookieName("token-hub-B")
	if a == b {
		t.Fatalf("cookie name must differ per token, both = %q", a)
	}
	if !strings.HasPrefix(a, authCookiePrefix) || !strings.HasPrefix(b, authCookiePrefix) {
		t.Fatalf("cookie names must share the %q prefix: %q, %q", authCookiePrefix, a, b)
	}
	// The suffix is a hash, never the token itself, so the name reveals no more
	// than the Cookie header's value beside it.
	if strings.Contains(a, "token-hub-A") {
		t.Fatalf("cookie name must not embed the raw token: %q", a)
	}
}

func checkAuthGuard_AllowsExemptRoutes(t *testing.T) {
	guard := AuthGuard("secret")
	h := guard(okHandler())
	// /auth/<token> bootstrap (exempt by path prefix, not exact match — the
	// token itself is irrelevant here since isAuthExempt never inspects it),
	// plus health and the non-sensitive PWA icons (so the OS can fetch the
	// home-screen icon without credentials at install time).
	for _, path := range []string{"/auth/x", "/api/health", "/assets/icon.svg", "/assets/icon-192.png", "/assets/icon-512.png", "/assets/icon-maskable-512.png"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("%s: code = %d, want 200", path, rec.Code)
		}
	}
	// The manifest must stay gated — it carries the capability token in start_url.
	req := httptest.NewRequest(http.MethodGet, "/manifest.webmanifest", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("manifest should require auth (it carries the token), got %d", rec.Code)
	}
}

// The path-form bootstrap must work through the full AuthGuard + HandleAuth
// stack: the guard lets /auth/<token> through un-checked (the token in the
// path IS the credential, verified by HandleAuth itself), and HandleAuth
// then authenticates it and sets the cookie. This is the fixed QR-pairing
// path: a path segment survives the iOS system scanner's query-string
// truncation before handoff to Safari, where the old ?token= form did not.
func checkAuthGuard_PathFormAuthenticatesEndToEnd(t *testing.T) {
	h := AuthGuard("secret")(HandleAuth("secret"))
	req := httptest.NewRequest(http.MethodGet, "/auth/secret", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("code = %d, want 302", rec.Code)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != cookieName("secret") {
		t.Errorf("path-form auth should set the auth cookie, got %+v", cookies)
	}
	if cookies[0].Value == "secret" {
		t.Errorf("cookie must not carry the raw capability token")
	}
}

// A browser visiting /auth/<token> must not receive the raw capability token
// in a cookie: RFC 6265 scopes cookies by host, not port, so co-located ports
// share the derived session cookie. The SPA also gets the token in the URL
// fragment for origin-scoped storage.
func checkHandleAuth_BrowserBootstrapUsesOriginScopedCredential(t *testing.T) {
	h := HandleAuth("secret")
	req := httptest.NewRequest(http.MethodGet, "/auth/secret?next=/settings", nil)
	req.Header.Set("Accept", "text/html")
	req.Header.Set("Sec-Fetch-Dest", "document")
	rec := httptest.NewRecorder()
	h(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("code = %d, want 302", rec.Code)
	}
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("Location: %v", err)
	}
	if loc.Path != "/" {
		t.Errorf("Location path = %q, want the SPA bootstrap at /", loc.Path)
	}
	if loc.Query().Get("token") != "" {
		t.Errorf("Location query must not carry the token: %q", loc.RawQuery)
	}
	fragment, err := url.ParseQuery(loc.Fragment)
	if err != nil {
		t.Fatalf("fragment: %v", err)
	}
	if fragment.Get("evener_auth") != "secret" {
		t.Errorf("fragment must carry the token for the SPA, got %q", loc.Fragment)
	}
	if fragment.Get("next") != "/settings" {
		t.Errorf("fragment next = %q, want /settings", fragment.Get("next"))
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != cookieName("secret") {
		t.Errorf("browser bootstrap should set the derived session cookie, got %d cookies", len(cookies))
	} else if cookies[0].Value == "secret" {
		t.Errorf("browser cookie must not carry the raw capability token")
	}
}

// A browser that still carries the pre-upgrade raw-token cookie must have it
// replaced on its first SPA sign-in, and the replacement must authenticate.
// The raw token remains valid as a bearer credential (unchanged).
func checkAuthCookie_LegacyRawCookieReplacedOnSPASignIn(t *testing.T) {
	const token = "secret"
	hubURL, err := url.Parse("http://hub.example.test/")
	if err != nil {
		t.Fatal(err)
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	jar.SetCookies(hubURL, []*http.Cookie{{Name: cookieName(token), Value: token, Path: "/"}})

	mux := http.NewServeMux()
	mux.HandleFunc("/auth/", HandleAuth(token))
	mux.Handle("/api/debug/subscriptions", okHandler())
	h := AuthGuard(token)(mux)
	get := func(path string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "http://hub.example.test"+path, nil)
		for name, value := range headers {
			req.Header.Set(name, value)
		}
		for _, c := range jar.Cookies(req.URL) {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	if rec := get("/api/debug/subscriptions", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("legacy raw cookie: code = %d, want 401", rec.Code)
	}

	rec := get("/auth/"+token, map[string]string{"Accept": "text/html", "Sec-Fetch-Dest": "document"})
	if rec.Code != http.StatusFound {
		t.Fatalf("sign-in code = %d, want 302", rec.Code)
	}
	jar.SetCookies(hubURL, rec.Result().Cookies())
	cookies := jar.Cookies(hubURL)
	if len(cookies) != 1 {
		t.Fatalf("jar has %d cookies, want 1", len(cookies))
	}
	if cookies[0].Name != cookieName(token) {
		t.Fatalf("replacement cookie name = %q, want %q", cookies[0].Name, cookieName(token))
	}
	if cookies[0].Value == token {
		t.Fatal("replacement cookie must not carry the raw capability token")
	}
	if rec := get("/api/debug/subscriptions", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("replacement cookie alone: code = %d, want 401", rec.Code)
	}
	if rec := get("/api/debug/subscriptions", map[string]string{"Authorization": "Bearer " + token}); rec.Code != http.StatusOK {
		t.Fatalf("replacement cookie plus bearer: code = %d, want 200", rec.Code)
	}

	req := httptest.NewRequest(http.MethodGet, "http://hub.example.test/api/debug/subscriptions", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	bearerRec := httptest.NewRecorder()
	h.ServeHTTP(bearerRec, req)
	if bearerRec.Code != http.StatusOK {
		t.Fatalf("raw bearer: code = %d, want 200", bearerRec.Code)
	}
}

// A top-level document request for a file or image must be served directly,
// not redirected to the SPA bootstrap: the SPA would rewrite the address and
// never request the resource.
func checkAuthGuard_QueryTokenDocumentOnDataRouteServesDirect(t *testing.T) {
	h := AuthGuard("secret")(okHandler())
	for _, path := range []string{
		"/doc/file?token=secret",
		"/doc/image?token=secret",
		"/manifest.webmanifest?token=secret",
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Accept", "text/html")
		req.Header.Set("Sec-Fetch-Dest", "document")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("%s: code = %d, want 200", path, rec.Code)
		}
		if loc := rec.Header().Get("Location"); loc != "" {
			t.Errorf("%s: unexpected redirect to %q", path, loc)
		}
	}
}

// A response served by a query-token credential must stay uncached even when
// the handler sets its own cache policy. Bearer-authenticated responses keep
// the handler's policy.
func checkAuthGuard_QueryTokenDirectResponseIsNoStore(t *testing.T) {
	h := AuthGuard("secret")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=86400, immutable")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("image"))
	}))
	for _, path := range []string{
		"/s/abc123/images/deadbeef?token=secret",
		"/doc/file?token=secret",
		"/manifest.webmanifest?token=secret",
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Sec-Fetch-Dest", "document")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("%s: Cache-Control = %q, want no-store", path, cc)
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/s/abc123/images/deadbeef", nil)
	req.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if cc := rec.Header().Get("Cache-Control"); cc != "public, max-age=86400, immutable" {
		t.Errorf("bearer response: Cache-Control = %q, want the handler policy", cc)
	}
}

// The static SPA shell carries no user data, so it is public. Every data
// route still requires the capability credential.
func checkAuthGuard_PublicShellNeedsNoCredential(t *testing.T) {
	h := AuthGuard("secret")(okHandler())
	for _, path := range []string{
		"/", "/new", "/schedules", "/settings", "/settings/launch",
		"/credentials", "/s/abc123", "/thread/abc123", "/popout.html",
		"/webassets/app.js", "/assets/icon.svg",
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("shell %s: code = %d, want 200", path, rec.Code)
		}
	}
	derived := authCookieForTest(t)
	for _, path := range []string{
		"/api/debug/subscriptions", "/manifest.webmanifest", "/rpc",
		"/s/abc123/images/deadbeef", "/doc/file?path=x", "/doc/image?path=x",
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(derived)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("data %s with cookie alone: code = %d, want 401", path, rec.Code)
		}
	}
}

// Cookies issued before the credential split stored the raw token. They must
// stop authenticating so an already-exposed browser cookie cannot be replayed.
func checkAuthGuard_RejectsLegacyRawTokenCookie(t *testing.T) {
	h := AuthGuard("secret")(okHandler())
	req := httptest.NewRequest(http.MethodGet, "/api/debug/subscriptions", nil)
	req.AddCookie(&http.Cookie{Name: cookieName("secret"), Value: "secret"})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("code = %d, want 401", rec.Code)
	}
}

// The query form is dead: JESSE'S RULING (2026-09-01) replaces it outright,
// with no backward compatibility. A GET to /auth?token=<valid> must not
// authenticate — not via HandleAuth (which no longer reads the query at
// all, see checkHandleAuth_IgnoresQueryToken) and not via AuthGuard's own
// any-route query-token self-heal (checkAuthGuard_AcceptsQueryTokenOnAnyGET),
// which excludes /auth specifically so it can't resurrect the old form.
func checkAuthGuard_RejectsQueryFormOnAuthEndpoint(t *testing.T) {
	h := AuthGuard("secret")(HandleAuth("secret"))
	req := httptest.NewRequest(http.MethodGet, "/auth?token=secret", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("code = %d, want 401 (query-form auth must be refused)", rec.Code)
	}
	if len(rec.Result().Cookies()) != 0 {
		t.Errorf("refused query-form auth must not set a cookie, got %+v", rec.Result().Cookies())
	}
}

func checkAuthGuard_RejectsMissingToken(t *testing.T) {
	guard := AuthGuard("secret")
	h := guard(okHandler())
	req := httptest.NewRequest(http.MethodGet, "/api/debug/subscriptions", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("code = %d, want 401", rec.Code)
	}
}

func checkAuthGuard_RejectsCookieAlone(t *testing.T) {
	guard := AuthGuard("secret")
	h := guard(okHandler())
	req := httptest.NewRequest(http.MethodGet, "/api/debug/subscriptions", nil)
	req.AddCookie(authCookieForTest(t))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("code = %d, want 401", rec.Code)
	}
}

func checkAuthGuard_AcceptsBearer(t *testing.T) {
	guard := AuthGuard("secret")
	h := guard(okHandler())
	req := httptest.NewRequest(http.MethodGet, "/api/debug/subscriptions", nil)
	req.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("code = %d, want 200", rec.Code)
	}
}

func checkAuthGuard_RejectsWrongToken(t *testing.T) {
	guard := AuthGuard("secret")
	h := guard(okHandler())
	req := httptest.NewRequest(http.MethodGet, "/api/debug/subscriptions", nil)
	req.AddCookie(&http.Cookie{Name: cookieName("secret"), Value: "nope"})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("code = %d, want 401", rec.Code)
	}
}

func checkAuthGuard_EmptyTokenBypassesAuth(t *testing.T) {
	// Empty token is the documented testing escape hatch.
	guard := AuthGuard("")
	h := guard(okHandler())
	req := httptest.NewRequest(http.MethodGet, "/api/debug/subscriptions", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("code = %d, want 200 (empty token bypasses)", rec.Code)
	}
}

func checkHandleAuth_ValidatesAndSetsCookie(t *testing.T) {
	h := HandleAuth("secret")
	req := httptest.NewRequest(http.MethodGet, "/auth/secret", nil)
	rec := httptest.NewRecorder()
	h(rec, req)
	if rec.Code != http.StatusFound {
		t.Errorf("code = %d, want 302", rec.Code)
	}
	got := rec.Result().Cookies()
	if len(got) != 1 || got[0].Name != cookieName("secret") {
		t.Errorf("cookie = %+v", got)
	}
	if got[0].Value == "secret" {
		t.Errorf("cookie must not carry the raw capability token")
	}
	// Lax, not Strict: iOS standalone (home-screen) launches are treated as
	// externally initiated navigations by WebKit, and Strict cookies are not
	// sent on those — the PWA relaunch would land on the 401 wall.
	if got[0].SameSite != http.SameSiteLaxMode || !got[0].HttpOnly {
		t.Errorf("cookie should be SameSite=Lax and HttpOnly: %+v", got[0])
	}
	if got[0].MaxAge != authCookieMaxAgeSeconds {
		t.Errorf("cookie MaxAge = %d, want %d", got[0].MaxAge, authCookieMaxAgeSeconds)
	}
	if got[0].Path != "/" {
		t.Errorf("cookie Path = %q, want /", got[0].Path)
	}
}

func checkHandleAuth_RejectsWrongToken(t *testing.T) {
	h := HandleAuth("secret")
	req := httptest.NewRequest(http.MethodGet, "/auth/nope", nil)
	rec := httptest.NewRecorder()
	h(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("code = %d, want 401", rec.Code)
	}
}

// The query form is gone: JESSE'S RULING (2026-09-01) replaces it outright,
// with no backward compatibility. A valid token in ?token= with nothing in
// the path must not authenticate — HandleAuth reads the path only.
func checkHandleAuth_IgnoresQueryToken(t *testing.T) {
	h := HandleAuth("secret")
	req := httptest.NewRequest(http.MethodGet, "/auth?token=secret", nil)
	rec := httptest.NewRecorder()
	h(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("code = %d, want 401 (HandleAuth must not read the query token)", rec.Code)
	}
}

func checkHandleAuth_HonorsNextParam(t *testing.T) {
	h := HandleAuth("secret")
	req := httptest.NewRequest(http.MethodGet, "/auth/secret?next=/settings/launch", nil)
	rec := httptest.NewRecorder()
	h(rec, req)
	if rec.Code != http.StatusFound {
		t.Errorf("code = %d, want 302", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/settings/launch" {
		t.Errorf("Location = %q, want /settings/launch", loc)
	}
}

func checkHandleAuth_RejectsExternalNext(t *testing.T) {
	h := HandleAuth("secret")
	req := httptest.NewRequest(http.MethodGet, "/auth/secret?next=http://evil.example.com/", nil)
	rec := httptest.NewRecorder()
	h(rec, req)
	if loc := rec.Header().Get("Location"); loc != "/" {
		t.Errorf("Location = %q, want / (external next rejected)", loc)
	}
}

// checkHandleAuth_NextStaysOnOrigin pins WIRE-05: a next value that a browser
// would resolve to a foreign origin must be replaced with "/". The string
// guard alone misses two WHATWG normalizations — a backslash is folded to "/"
// for http(s), so "/\evil" becomes the network-path reference "//evil"; and
// the URL parser strips ASCII tab and newline before parsing, so "/\t/evil"
// collapses to "//evil". Every accepted Location is resolved under the same
// browser semantics and must keep the hub's own origin. The legitimate local
// cases (including a percent-encoded backslash, which the parser leaves
// encoded) must survive untouched.
func checkHandleAuth_NextStaysOnOrigin(t *testing.T) {
	const base = "http://hub.invalid/"
	h := HandleAuth("secret")
	cases := []struct {
		name string
		next string
		want string
	}{
		{"local path", "/settings/launch", "/settings/launch"},
		{"local path with query and fragment", "/a/b?x=1#frag", "/a/b?x=1#frag"},
		{"bare slash", "/", "/"},
		{"percent-encoded backslash stays local", "/%5Cevil.example.com/", "/%5Cevil.example.com/"},
		{"absolute external", "http://evil.example.com/", "/"},
		{"protocol relative", "//evil.example.com/", "/"},
		{"slash backslash external", `/\evil.example.com/`, "/"},
		{"slashes and backslashes external", `/\\evil.example.com/`, "/"},
		{"tab collapsed to network path", "/\t/evil.example.com/", "/"},
		{"newline collapsed to network path", "/\n/evil.example.com/", "/"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// The query is percent-encoded on the wire; a backslash arrives as
			// %5C and a tab as %09, so this also covers the encoded forms the
			// browser-facing URL carries.
			target := "/auth/secret?" + url.Values{"next": {tc.next}}.Encode()
			req := httptest.NewRequest(http.MethodGet, target, nil)
			rec := httptest.NewRecorder()
			h(rec, req)
			if rec.Code != http.StatusFound {
				t.Fatalf("code = %d, want 302", rec.Code)
			}
			loc := rec.Header().Get("Location")
			if loc != tc.want {
				t.Fatalf("Location = %q, want %q", loc, tc.want)
			}
			if got := whatwgOriginForTest(base, loc); got != "hub.invalid" {
				t.Fatalf("Location %q resolves to origin %q under browser semantics, want hub.invalid", loc, got)
			}
		})
	}
}

// whatwgOriginForTest resolves a redirect Location against base the way a
// browser does: it drops ASCII tab and newline (the URL parser removes them),
// folds backslashes to forward slashes for the special http(s) scheme, then
// resolves the reference. A reference that escapes base yields the foreign
// host, which is what the WIRE-05 check forbids.
func whatwgOriginForTest(base, ref string) string {
	ref = strings.Map(func(r rune) rune {
		switch r {
		case '\t', '\n', '\r':
			return -1
		}
		return r
	}, ref)
	ref = strings.ReplaceAll(ref, `\`, "/")
	b, err := url.Parse(base)
	if err != nil {
		panic(err)
	}
	u, err := b.Parse(ref)
	if err != nil {
		return "<parse error>"
	}
	return u.Host
}

func checkAuthURLFor(t *testing.T) {
	got := AuthURLFor("http://magic-kingdom:9180/", "tok")
	want := "http://magic-kingdom:9180/auth/tok"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// The token is a path segment now, so it's escaped with url.PathEscape (not
// url.QueryEscape): "&" is unreserved in a path segment and stays literal,
// while "#" (fragment start) and "%" (the escape character itself) are
// still escaped.
func TestAuthURLFor_EncodesSpecialCharacters(t *testing.T) {
	got := AuthURLFor("http://hub.example.test:9180", "tok&en#frag%ile")
	want := "http://hub.example.test:9180/auth/tok&en%23frag%25ile"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestHandleAuth_RedirectIsNoStore(t *testing.T) {
	h := HandleAuth("secret")
	req := httptest.NewRequest(http.MethodGet, "/auth/secret", nil)
	rec := httptest.NewRecorder()
	h(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("code = %d, want 302", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", cc)
	}
}

func checkLoadOrCreateAuthToken_EmptyRoot(t *testing.T) {
	_, err := LoadOrCreateAuthToken("")
	if err == nil {
		t.Fatal("expected error for empty hubStateRoot")
	}
	if !strings.Contains(err.Error(), "hub state root not configured") {
		t.Errorf("error should be the unconfigured-root branch, got %v", err)
	}
	_, err = LoadOrCreateAuthToken("   ")
	if err == nil {
		t.Fatal("expected error for whitespace-only hubStateRoot")
	}
	if !strings.Contains(err.Error(), "hub state root not configured") {
		t.Errorf("error should be the unconfigured-root branch, got %v", err)
	}
}

func checkLoadOrCreateAuthToken_MkdirAllError(t *testing.T) {
	dir := t.TempDir()
	// Create a file where the parent of hubStateRoot should be a directory.
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(blocker, "root")
	_, err := LoadOrCreateAuthToken(root)
	if err == nil {
		t.Fatal("expected error when MkdirAll fails")
	}
	if !strings.Contains(err.Error(), "mkdir") {
		t.Errorf("error should be from the mkdir path, got %v", err)
	}
}

func checkLoadOrCreateAuthToken_ReadFileError(t *testing.T) {
	root := t.TempDir()
	// Make the token path itself a directory. ReadFile opens it fine but the
	// first Read returns EISDIR ("is a directory"), which is a non-ErrNotExist
	// error — root-proof, since reading a directory fails regardless of uid.
	if err := os.Mkdir(filepath.Join(root, TokenFileName), 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := LoadOrCreateAuthToken(root)
	if err == nil {
		t.Fatal("expected error when read file fails")
	}
	if !strings.Contains(err.Error(), "read") {
		t.Errorf("error should be from the read path, got %v", err)
	}
}

func checkLoadOrCreateAuthToken_DoesNotFollowSymlinkAtTempName(t *testing.T) {
	root := t.TempDir()
	victim := filepath.Join(root, "victim")
	if err := os.WriteFile(victim, []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(root, TokenFileName+".tmp")); err != nil {
		t.Fatal(err)
	}
	tok, err := LoadOrCreateAuthToken(root)
	if err != nil {
		t.Fatalf("LoadOrCreateAuthToken: %v", err)
	}
	if got, _ := os.ReadFile(victim); string(got) != "untouched" {
		t.Fatalf("token write followed the planted symlink: victim = %q", got)
	}
	again, err := LoadOrCreateAuthToken(root)
	if err != nil || again != tok {
		t.Fatalf("second load = %q, %v; want the persisted token %q", again, err, tok)
	}
}

func checkAuthGuard_ReturnsHTMLForBrowser(t *testing.T) {
	guard := AuthGuard("secret")
	h := guard(okHandler())
	req := httptest.NewRequest(http.MethodGet, "/api/debug/subscriptions", nil)
	req.Header.Set("Accept", "text/html")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("code = %d, want 401", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Unauthorized") {
		t.Errorf("body missing 'Unauthorized': %q", body)
	}
}

// A document navigation carrying the capability token in the query must hand
// the token to the SPA through the URL fragment, never a cookie: cookies are
// host-scoped, so a co-located port would receive the capability. The token
// must also be stripped from the query the SPA finally opens.
func checkAuthGuard_QueryTokenBootstrapsDocumentWithoutCookie(t *testing.T) {
	guard := AuthGuard("secret")
	h := guard(okHandler())
	req := httptest.NewRequest(http.MethodGet, "/s/abc123?token=secret&pane=details", nil)
	req.Header.Set("Accept", "text/html")
	req.Header.Set("Sec-Fetch-Dest", "document")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("code = %d, want 302", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", cc)
	}
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("Location: %v", err)
	}
	if loc.Path != "/" {
		t.Errorf("Location path = %q, want the SPA bootstrap at /", loc.Path)
	}
	if loc.Query().Get("token") != "" {
		t.Errorf("Location query still carries the token: %q", loc.RawQuery)
	}
	fragment, err := url.ParseQuery(loc.Fragment)
	if err != nil {
		t.Fatalf("fragment: %v", err)
	}
	if fragment.Get("evener_auth") != "secret" {
		t.Errorf("fragment must carry the token for the SPA, got %q", loc.Fragment)
	}
	if fragment.Get("next") != "/s/abc123?pane=details" {
		t.Errorf("fragment next = %q, want the clean deep link", fragment.Get("next"))
	}
	if len(rec.Result().Cookies()) != 0 {
		t.Errorf("document bootstrap must not set a cookie, got %+v", rec.Result().Cookies())
	}
}

// Subresource and WebSocket requests cannot follow a bootstrap redirect, so a
// valid query token authenticates them directly without setting a cookie.
func checkAuthGuard_QueryTokenDirectForSubresource(t *testing.T) {
	h := AuthGuard("secret")(okHandler())
	for _, path := range []string{
		"/rpc?token=secret",
		"/s/abc123/images/deadbeef?token=secret",
		"/manifest.webmanifest?token=secret",
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("%s: code = %d, want 200", path, rec.Code)
		}
		if len(rec.Result().Cookies()) != 0 {
			t.Errorf("%s: query-token auth must not set a cookie, got %+v", path, rec.Result().Cookies())
		}
	}
}

func TestAuthGuard_QueryTokenRedirectIsNoStore(t *testing.T) {
	guard := AuthGuard("secret")
	req := httptest.NewRequest(http.MethodGet, "/settings?token=secret", nil)
	req.Header.Set("Accept", "text/html")
	rec := httptest.NewRecorder()
	guard(okHandler()).ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("code = %d, want 302", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", cc)
	}
}

func checkAuthGuard_RejectsWrongQueryToken(t *testing.T) {
	guard := AuthGuard("secret")
	h := guard(okHandler())
	req := httptest.NewRequest(http.MethodGet, "/api/debug/subscriptions?token=nope", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("code = %d, want 401", rec.Code)
	}
	if len(rec.Result().Cookies()) != 0 {
		t.Errorf("wrong query token must not set a cookie")
	}
}

func checkAuthGuard_IgnoresQueryTokenOnPOST(t *testing.T) {
	guard := AuthGuard("secret")
	h := guard(okHandler())
	req := httptest.NewRequest(http.MethodPost, "/rpc?token=secret", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("code = %d, want 401 (query token is GET-navigation-only)", rec.Code)
	}
}

// The 401 wall must never be cacheable: a cached 401 page in a PWA/browser
// cache would keep an already re-authorized app stuck on the wall.
func checkAuthGuard_401IsNoStore(t *testing.T) {
	guard := AuthGuard("secret")
	h := guard(okHandler())
	for _, accept := range []string{"text/html", "application/json"} {
		req := httptest.NewRequest(http.MethodGet, "/api/debug/subscriptions", nil)
		req.Header.Set("Accept", accept)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("code = %d, want 401", rec.Code)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("Accept %s: Cache-Control = %q, want no-store", accept, cc)
		}
	}
}

// Every cookie-authenticated request slides the cookie's one-year expiry
// forward, so an installed PWA's jar never ages out while in use.
func checkAuthGuard_RefreshesDerivedCookieOnAuthenticatedRequest(t *testing.T) {
	guard := AuthGuard("secret")
	h := guard(okHandler())
	req := httptest.NewRequest(http.MethodGet, "/api/debug/subscriptions", nil)
	req.Header.Set("Authorization", "Bearer secret")
	req.AddCookie(authCookieForTest(t))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200", rec.Code)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != cookieName("secret") || cookies[0].MaxAge != authCookieMaxAgeSeconds {
		t.Errorf("authenticated request should refresh the derived cookie, got %d cookies", len(cookies))
	}
}

// Bearer-authenticated (scripted) requests must not get a Set-Cookie.
func checkAuthGuard_NoCookieRefreshForBearer(t *testing.T) {
	guard := AuthGuard("secret")
	h := guard(okHandler())
	req := httptest.NewRequest(http.MethodGet, "/api/debug/subscriptions", nil)
	req.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200", rec.Code)
	}
	if len(rec.Result().Cookies()) != 0 {
		t.Errorf("bearer auth should not set cookies, got %+v", rec.Result().Cookies())
	}
}

func checkAuthGuard_ReturnsPlainForAPI(t *testing.T) {
	guard := AuthGuard("secret")
	h := guard(okHandler())
	req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	req.Header.Set("Accept", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("code = %d, want 401", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "unauthorized") {
		t.Errorf("body missing 'unauthorized': %q", body)
	}
}
