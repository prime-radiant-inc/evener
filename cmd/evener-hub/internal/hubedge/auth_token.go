// Package hubedge implements capability-URL / cookie authentication for the
// hub web edge: token load/create, the AuthGuard + HandleAuth middleware,
// bearer/cookie extraction, and constant-time comparison. It is the
// authentication half of the hub's HTTP security edge (sibling of httpsec).
package hubedge

import (
	"crypto/rand"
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

	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/execsupport/fsatomic"
)

// Capability-URL authentication for the hub web edge.
//
// The hub generates (or loads) a long-lived random token at startup. The
// sign-in links it prints carry a single-use code instead (sign_in_code.go).
// A pairing link carries a secret made for one device (device_secret.go). A link
// holding the token itself, as older bookmarks and installed apps do, keeps
// working: the /auth/<token> handler validates the token. Either way the hub
// sets a httpOnly + SameSite=Lax cookie, named per-hub (cookieName) so hubs
// sharing a host don't clobber each other's cookie. The cookie holds a random
// secret of that browser's own (BrowserSessions), never the token.
// Every subsequent request must carry the cookie, or an "Authorization: Bearer"
// header with a paired device's secret or, for scripted clients and phones
// paired by an older hub, the token itself.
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

	// TokenFileName is the basename inside hub_state_root for the token.
	TokenFileName = userdirs.HubTokenFileName

	// authCookieMaxAgeSeconds is one year from the browser's last request.
	authCookieMaxAgeSeconds = 365 * 24 * 60 * 60
)

// ErrHubStateRootNotConfigured reports that the hub state root was blank, so
// there is nowhere to load or create the auth token.
var ErrHubStateRootNotConfigured = errors.New("hub state root not configured")

// cookieName is the auth cookie's per-hub name: authCookiePrefix plus a short
// hash of the hub's token. Distinct tokens yield distinct names, so hubs on
// the same host never clobber each other's cookie. The name is only a jar-slot
// key, never an authentication input — the guard authenticates the cookie's
// *value*. So a fast non-cryptographic hash (fnv, as hubcore/roster.go and
// past.go already use for namespacing) is right-sized here; the suffix is a
// 64-bit hash of a 256-bit random token, which cannot be turned back into it.
func cookieName(token string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(token))
	return authCookiePrefix + "_" + base64.RawURLEncoding.EncodeToString(h.Sum(nil))
}

// LoadOrCreateAuthToken returns the existing token at
// $hubStateRoot/auth-token, or generates a fresh 256-bit token and
// persists it. The file is created with mode 0600.
func LoadOrCreateAuthToken(hubStateRoot string) (string, error) {
	return loadOrCreateAuthToken(hubStateRoot, rand.Reader)
}

func loadOrCreateAuthToken(hubStateRoot string, random io.Reader) (string, error) {
	if strings.TrimSpace(hubStateRoot) == "" {
		return "", ErrHubStateRootNotConfigured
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

// bearerToken returns the request's Authorization: Bearer credential, or ""
// when it presents none.
func bearerToken(r *http.Request) string {
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		return strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	}
	return ""
}

// tokensEqual compares in constant time. Both empty returns false.
func tokensEqual(presented, expected string) bool {
	if presented == "" || expected == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(presented), []byte(expected)) == 1
}

// isAuthExempt reports whether a path is reachable without
// authentication. /auth/<token> is the bootstrap — the token in the path
// IS the credential, checked by HandleAuth itself, so the guard must let
// the request through unchecked to reach it; /api/health is for liveness
// checks; the PWA icons are a non-sensitive logo that the OS may fetch
// without credentials when installing to the home screen (the manifest
// stays gated — it carries the requester's own credential).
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

// AuthGuard returns middleware that requires a signed-in browser's cookie, or a
// bearer header holding a paired device's secret or the hub token, for every
// route isAuthExempt does not name.
//
// An empty token disables the guard entirely. This is a testing-only
// escape hatch — main.go always calls LoadOrCreateAuthToken before
// constructing the WebConfig, so a live hub never sees an empty token.
func AuthGuard(sessions *BrowserSessions) func(http.Handler) http.Handler {
	token := sessions.token
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if token == "" {
				next.ServeHTTP(w, r)
				return
			}
			if isAuthExempt(r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			secret, signedIn := sessions.fromCookie(r)
			bearer := ""
			if !signedIn {
				bearer = sessions.fromBearer(r)
				signedIn = bearer != ""
			}
			if !signedIn {
				// Self-heal: accept the capability token in the query string on
				// any GET other than /auth itself, set the cookie, and redirect
				// with the token stripped. An iOS standalone (home-screen)
				// relaunch restores the last-viewed URL into a cookie jar that
				// may have lost the cookie; this lets any other tokened URL
				// recover. /auth is excluded deliberately: its own token now
				// lives in the path (see HandleAuth), and JESSE'S RULING
				// (2026-09-01) replaces the query form outright, with no
				// backward compatibility — accepting ?token= here for /auth
				// would resurrect exactly the form that was removed.
				if r.Method == http.MethodGet && !strings.HasPrefix(r.URL.Path, "/auth") && tokensEqual(r.URL.Query().Get("token"), token) {
					sessions.signIn(w, r, token)
					q := r.URL.Query()
					q.Del("token")
					clean := *r.URL
					clean.RawQuery = q.Encode()
					// This redirect processes a capability URL. Never let a
					// shared or browser cache retain either the redirect or its
					// token-bearing request context.
					w.Header().Set("Cache-Control", "no-store")
					http.Redirect(w, r, clean.RequestURI(), http.StatusFound)
					return
				}
				// A cached 401 wall would keep a re-authorized client stuck.
				w.Header().Set("Cache-Control", "no-store")
				if strings.Contains(r.Header.Get("Accept"), "text/html") {
					http.Error(w,
						"Unauthorized.\n\n"+
							"This browser isn't signed in to this hub. Run\n"+
							"'evener hub login-url' on the hub's computer, then open\n"+
							"the link it prints here.",
						http.StatusUnauthorized)
					return
				}
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			// Slide the cookie's expiry forward on every cookie-authed
			// request so an installed PWA's jar never ages out while the
			// app is in use. Bearer (native and scripted) clients get no cookie.
			if secret != "" {
				setAuthCookie(w, token, secret)
			} else if !tokensEqual(bearer, token) {
				secret = bearer
			}
			if secret != "" {
				var done func()
				r, done = sessions.Admit(r, hashBrowserSecret(secret))
				defer done()
			}
			next.ServeHTTP(w, r)
		})
	}
}

// setAuthCookie writes the long-lived auth cookie holding a browser's own
// secret, under the name derived from the hub's token. SameSite=Lax, not Strict:
// iOS treats a standalone (home-screen) web-app launch as an externally
// initiated top-level navigation and omits Strict cookies on it, which sent
// every PWA relaunch to the 401 wall. Lax still withholds the cookie from
// cross-site subresource and POST requests.
func setAuthCookie(w http.ResponseWriter, token, secret string) {
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName(token),
		Value:    secret,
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

// HandleAuth implements GET /auth/<t>: validates the credential carried in the
// path (mounted as a subtree, e.g. "/auth/", so the full remainder of the
// path after the prefix is the credential — matching the existing /s/ and
// /thread/ prefix-route convention), signs the browser in, and redirects
// to /. The credential is the hub token, a device secret, or the secret of a
// signed-in browser whose session an installed app shares (SignInPath). It lives
// in the path, not a query parameter, because the iOS system QR-code scanner
// truncates a scanned URL's query string before handoff to Safari, silently
// dropping a query-string credential.
func HandleAuth(sessions *BrowserSessions) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		presented := strings.TrimPrefix(r.URL.Path, "/auth/")
		if !sessions.signIn(w, r, presented) {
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
