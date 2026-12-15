// Package hubedge implements capability-URL / bearer authentication for the
// hub web edge: token load/create, the AuthGuard + HandleAuth middleware,
// bearer extraction, and constant-time comparison. It is the
// authentication half of the hub's HTTP security edge (sibling of httpsec).
package hubedge

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"primeradiant.com/evener/execsupport/fsatomic"
)

// Capability-URL authentication for the hub web edge.
//
// The token rides in the path, not a query parameter, because the iOS
// system QR-code scanner truncates a scanned URL's query string before
// handing off to Safari, silently dropping a query-string token; a path
// segment survives that truncation. The query form is gone outright (no
// backward compatibility): HandleAuth reads the path only.
//
// The token lives in $hub_state_root/auth-token (mode 0600). Delete the
// file while the hub is stopped, then restart to generate a replacement.
// Changing the file alone does not update a running guard or close connections.

const (
	// authCookiePrefix begins the cookie key set after a successful /auth
	// visit. The full name is per-hub (cookieName): a stable suffix derived
	// from the hub's own token. Cookies are not isolated by port (RFC 6265),
	// so two hubs sharing a host (a persistent hub plus an ephemeral test
	// one, a restart with a rotated token) would otherwise collide on one
	// shared cookie slot — the later hub's /auth overwrites the earlier
	// hub's cookie, 401ing the earlier hub on its next reload until the user
	// re-visits its /auth/<token> URL. A per-token name gives each hub its
	// own slot in the browser's by-name jar.
	authCookiePrefix = "evener_hub_auth"

	// authTokenFragment is the URL-fragment key that carries the capability
	// token from /auth to the SPA. Fragments are never sent to another
	// origin, so a co-located port cannot read this credential.
	authTokenFragment = "evener_auth"

	// TokenFileName is the basename inside hub_state_root for the token.
	TokenFileName = "auth-token"

	// authCookieMaxAgeSeconds is one year — the token is the secret, not
	// the cookie, so long expiry is fine.
	authCookieMaxAgeSeconds = 365 * 24 * 60 * 60
)

func cookieName(token string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(token))
	return authCookiePrefix + "_" + base64.RawURLEncoding.EncodeToString(h.Sum(nil))
}

// derivedCredential keeps the raw capability token out of cookies. Values
// issued by older versions, which stored the token itself, no longer authenticate.
func derivedCredential(token, purpose string) string {
	mac := hmac.New(sha256.New, []byte(token))
	_, _ = mac.Write([]byte(purpose))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func cookieCredential(token string) string {
	return derivedCredential(token, "evener-hub-cookie-v1")
}

// CookieCredentialValid reports whether presented is the derived session
// credential for token. It is the single check for the human-presence
// signal; callers must not treat it as authentication or compare a
// presented cookie against the raw token.
func CookieCredentialValid(presented, token string) bool {
	return tokensEqual(presented, cookieCredential(token))
}

// LoadOrCreateAuthToken returns the existing token at
// $hubStateRoot/auth-token, or generates a fresh 256-bit token and
// persists it. The file is created with mode 0600.
func LoadOrCreateAuthToken(hubStateRoot string) (string, error) {
	return loadOrCreateAuthToken(hubStateRoot, rand.Reader)
}

func loadOrCreateAuthToken(hubStateRoot string, random io.Reader) (string, error) {
	if strings.TrimSpace(hubStateRoot) == "" {
		return "", errors.New("hub state root not configured")
	}
	if err := os.MkdirAll(hubStateRoot, 0o700); err != nil {
		return "", fmt.Errorf("auth token: mkdir %s: %w", hubStateRoot, err)
	}
	path := filepath.Join(hubStateRoot, TokenFileName)
	data, err := os.ReadFile(path)
	if err == nil {
		if tok := strings.TrimSpace(string(data)); tok != "" {
			return tok, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("auth token: read %s: %w", path, err)
	}

	var buf [32]byte
	if _, err := io.ReadFull(random, buf[:]); err != nil {
		return "", fmt.Errorf("auth token: rand: %w", err)
	}
	tok := base64.RawURLEncoding.EncodeToString(buf[:])
	if err := fsatomic.Write(path, []byte(tok+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("auth token: write %s: %w", path, err)
	}
	return tok, nil
}

// tokenFromRequest extracts a valid bearer credential from the
// Authorization header. The derived cookie is a human-presence signal only,
// never an authentication input; CookieCredentialValid is the check for that
// signal. Empty string means "not presented."
func tokenFromRequest(r *http.Request, expected string) string {
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		if presented := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer ")); tokensEqual(presented, expected) {
			return expected
		}
	}
	return ""
}

// isSPAPagePath reports whether path is a client-side SPA page route. These
// are the only routes that use the fragment bootstrap redirect; file, image,
// manifest, and static-asset requests are served directly with their token.
func isSPAPagePath(path string) bool {
	switch path {
	case "/", "/new", "/schedules", "/settings", "/credentials":
		return true
	}
	if strings.HasPrefix(path, "/settings/") || strings.HasPrefix(path, "/thread/") {
		return true
	}
	rest, ok := strings.CutPrefix(path, "/s/")
	return ok && rest != "" && !strings.Contains(rest, "/")
}

// isPublicShellRequest reports whether a request only needs the static SPA
// shell. The shell carries no user data; every data route requires the
// capability credential. Unknown paths stay gated.
func isPublicShellRequest(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	path := r.URL.Path
	return isSPAPagePath(path) || path == "/popout.html" ||
		strings.HasPrefix(path, "/webassets/") || strings.HasPrefix(path, "/assets/")
}

// isBrowserRequest reports whether the request came from a browser context.
// Sec-Fetch-* is set by every modern browser on navigations and subresource
// requests; the Accept fallback covers older ones.
func isBrowserRequest(r *http.Request) bool {
	return r.Header.Get("Sec-Fetch-Dest") != "" ||
		strings.Contains(r.Header.Get("Accept"), "text/html")
}

// isDocumentNavigation reports whether the request is a top-level (or frame)
// document load, which can follow the fragment bootstrap redirect.
func isDocumentNavigation(r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	if dest := r.Header.Get("Sec-Fetch-Dest"); dest != "" {
		return dest == "document" || dest == "iframe" || dest == "frame"
	}
	return strings.Contains(r.Header.Get("Accept"), "text/html")
}

// authBootstrapURL hands the capability token to the SPA in a fragment on
// the shell root. Fragments never reach the server or another origin; the
// SPA moves the token into origin-scoped storage before opening next.
func authBootstrapURL(next, token string) string {
	return "/#" + authTokenFragment + "=" + url.QueryEscape(token) + "&next=" + url.QueryEscape(next)
}

// cleanRequestURI is the request URI with the capability token removed.
func cleanRequestURI(r *http.Request) string {
	q := r.URL.Query()
	q.Del("token")
	clean := *r.URL
	clean.RawQuery = q.Encode()
	return clean.RequestURI()
}

// tokensEqual compares in constant time. Both empty returns false.
func tokensEqual(presented, expected string) bool {
	if presented == "" || expected == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(presented), []byte(expected)) == 1
}

// isDocumentDownloadHead identifies the whole-file representation whose
// metadata a HEAD request may read with the same query credential as GET.
func isDocumentDownloadHead(r *http.Request) bool {
	return r.Method == http.MethodHead && r.URL.Path == "/doc/file" && r.URL.Query().Get("format") == "download"
}

// isAuthExempt reports whether a path is reachable without
// authentication. /auth/<token> is the bootstrap — the token in the path
// IS the credential, checked by HandleAuth itself, so the guard must let
// the request through unchecked to reach it; /api/health is for liveness
// checks; the PWA icons are a non-sensitive logo that the OS may fetch
// without credentials when installing to the home screen (the manifest
// stays gated — it carries the capability token).
func isAuthExempt(path string) bool {
	if strings.HasPrefix(path, "/auth/") {
		return true
	}
	switch path {
	case "/api/health",
		"/assets/icon.svg", "/assets/icon-192.png",
		"/assets/icon-512.png", "/assets/icon-maskable-512.png":
		return true
	}
	return false
}

// noStoreResponseWriter forces no-store over a handler's cache policy.
type noStoreResponseWriter struct{ http.ResponseWriter }

func (w noStoreResponseWriter) WriteHeader(code int) {
	w.Header().Set("Cache-Control", "no-store")
	w.ResponseWriter.WriteHeader(code)
}

func (w noStoreResponseWriter) Write(p []byte) (int, error) {
	w.Header().Set("Cache-Control", "no-store")
	return w.ResponseWriter.Write(p)
}

func (w noStoreResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// An empty token disables the guard entirely. This is a testing-only
// escape hatch — main.go always calls LoadOrCreateAuthToken before
// constructing the WebConfig, so a live hub never sees an empty token.
func AuthGuard(token string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if token == "" || isAuthExempt(r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			if tokensEqual(tokenFromRequest(r, token), token) {
				// Slide the derived cookie's expiry forward when a bearer-authenticated
				// request also presents it. Bearer-only clients get no cookie.
				if c, err := r.Cookie(cookieName(token)); err == nil && CookieCredentialValid(c.Value, token) {
					setAuthCookie(w, token)
				}
				next.ServeHTTP(w, r)
				return
			}
			// A capability URL may bootstrap the SPA or a subresource. Document
			// navigations get the fragment bootstrap so the token lands in
			// origin-scoped storage; subresources and WebSockets are served
			// directly because they cannot follow a bootstrap redirect. /auth
			// is excluded: its token lives in the path (see HandleAuth), and
			// accepting ?token= there would resurrect the removed query form.
			if (r.Method == http.MethodGet || isDocumentDownloadHead(r)) &&
				!strings.HasPrefix(r.URL.Path, "/auth") && tokensEqual(r.URL.Query().Get("token"), token) {
				// This redirect processes a capability URL; never cache it.
				w.Header().Set("Cache-Control", "no-store")
				if isDocumentNavigation(r) && isSPAPagePath(r.URL.Path) {
					http.Redirect(w, r, authBootstrapURL(cleanRequestURI(r), token), http.StatusFound)
					return
				}
				if r.URL.Path == "/rpc" {
					// WebSocket upgrades need the raw ResponseWriter for hijacking.
					next.ServeHTTP(w, r)
					return
				}
				next.ServeHTTP(noStoreResponseWriter{w}, r)
				return
			}
			// The static SPA shell carries no user data, so it is public. Every
			// data route stays behind the capability credential above.
			if isPublicShellRequest(r) {
				next.ServeHTTP(w, r)
				return
			}
			// A cached 401 wall would keep a re-authorized client stuck.
			w.Header().Set("Cache-Control", "no-store")
			if strings.Contains(r.Header.Get("Accept"), "text/html") {
				http.Error(w,
					"Unauthorized.\n\n"+
						"This browser hasn't been authorized for this hub. Get the\n"+
						"auth URL from the hub operator (logged at startup) or read\n"+
						"the auth token from "+TokenFileName+" in the hub state\n"+
						"directory, then visit /auth/<value>.",
					http.StatusUnauthorized)
				return
			}
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		})
	}
}

func setAuthCookie(w http.ResponseWriter, token string) {
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName(token),
		Value:    cookieCredential(token),
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		// Secure is intentionally false: hub may serve plain HTTP on
		// loopback or a Tailscale-only address. Set Secure=true via
		// reverse proxy if you front the hub with TLS.
		Secure: false,
		MaxAge: authCookieMaxAgeSeconds,
	})
}

func HandleAuth(token string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		presented := strings.TrimPrefix(r.URL.Path, "/auth/")
		if !tokensEqual(presented, token) {
			http.Error(w, "invalid token", http.StatusUnauthorized)
			return
		}
		next := r.URL.Query().Get("next")
		if !isLocalNextPath(next) {
			next = "/"
		}
		// This redirect processes a capability URL. Never let a shared or
		// browser cache retain either the redirect or its token-bearing
		// request context.
		w.Header().Set("Cache-Control", "no-store")
		if isBrowserRequest(r) {
			// The raw capability token must not ride in a cookie: cookies are
			// host-scoped, so co-located ports would receive it. Set the
			// derived session cookie and hand the token to the SPA in the
			// fragment for origin-scoped storage.
			setAuthCookie(w, token)
			http.Redirect(w, r, authBootstrapURL(next, token), http.StatusFound)
			return
		}
		setAuthCookie(w, token)
		http.Redirect(w, r, next, http.StatusFound)
	}
}

// isLocalNextPath reports whether next is safe to hand to http.Redirect as an
// origin-relative local path. A browser parses the Location value with WHATWG
// URL semantics, which normalize two shapes the plain "begins with / but not
// //" guard misses: a backslash is folded to "/" for the special http(s)
// scheme, so "/\evil" becomes the network-path reference "//evil" and escapes
// the origin; and ASCII tab, newline, and carriage return are stripped before
// parsing, so "/\t/evil" collapses to "//evil" likewise. Reject any literal
// backslash or control character, then confirm the parsed target is
// origin-relative with no scheme or host. A percent-encoded backslash stays
// encoded in a browser path and is therefore a legitimate local path.
func isLocalNextPath(next string) bool {
	if next == "" || next[0] != '/' || strings.HasPrefix(next, "//") {
		return false
	}
	if strings.Contains(next, `\`) {
		return false
	}
	for i := 0; i < len(next); i++ {
		if next[i] < 0x20 || next[i] == 0x7f {
			return false
		}
	}
	u, err := url.Parse(next)
	if err != nil || u.Scheme != "" || u.Host != "" {
		return false
	}
	return strings.HasPrefix(u.Path, "/")
}

// AuthURLFor constructs the visible auth URL for a given external base
// (e.g., "http://magic-kingdom.tailnet.ts.net:9180"). The base should
// NOT include a trailing slash. The token is escaped for a path segment
// (not a query parameter) so it survives the iOS system QR scanner's
// query-string truncation before handoff to Safari.
func AuthURLFor(base, token string) string {
	base = strings.TrimRight(base, "/")
	return base + "/auth/" + url.PathEscape(token)
}
