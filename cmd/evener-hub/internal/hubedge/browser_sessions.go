package hubedge

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"primeradiant.com/evener/execsupport/fsatomic"
)

const (
	// browserSessionsFileName is the basename, beside TokenFileName, of the
	// signed-in browsers' records.
	browserSessionsFileName = "browser-sessions.json"

	// browserUseInterval is how stale a record's LastUsedAt may get before a
	// request rewrites the file, so use costs at most one write per browser
	// per interval.
	browserUseInterval = 24 * time.Hour

	// browserSessionLifetime is how long an unused browser stays signed in:
	// the cookie's own lifetime, plus the staleness LastUsedAt may carry.
	browserSessionLifetime = authCookieMaxAgeSeconds*time.Second + browserUseInterval

	// browserUpgradeWindow is how long requests from one browser that still
	// present the hub token as their cookie share one new secret.
	browserUpgradeWindow = time.Minute

	maxBrowserUserAgentBytes = 512
)

// browserSession describes one signed-in browser. Its key in the store is the
// hash of the secret in that browser's cookie; the hub never stores the secret.
type browserSession struct {
	UserAgent  string    `json:"user_agent"`
	CreatedAt  time.Time `json:"created_at"`
	LastUsedAt time.Time `json:"last_used_at"`
}

// browserSessionsFile is the durable form. CookieName ties the sessions to the
// hub token that admitted them, so replacing the token signs every browser out.
type browserSessionsFile struct {
	CookieName string                    `json:"cookie_name"`
	Sessions   map[string]browserSession `json:"sessions"`
}

// BrowserSessions holds the browsers signed in to one hub.
type BrowserSessions struct {
	path       string // empty keeps sessions in memory only
	cookieName string
	log        *slog.Logger

	mu       sync.Mutex
	sessions map[string]browserSession
	upgrades map[string]browserUpgrade
}

type browserUpgrade struct {
	secret string
	at     time.Time
}

// LoadBrowserSessions reads the browsers signed in with token from
// hubStateRoot, beside the token itself. An unreadable file costs those
// browsers a new sign-in and never stops the hub. Without a state root, or
// without a token to guard anything, sessions live in memory.
func LoadBrowserSessions(hubStateRoot, token string, log *slog.Logger) *BrowserSessions {
	b := &BrowserSessions{
		cookieName: cookieName(token),
		log:        log,
		sessions:   map[string]browserSession{},
		upgrades:   map[string]browserUpgrade{},
	}
	if hubStateRoot == "" || token == "" {
		return b
	}
	b.path = filepath.Join(hubStateRoot, browserSessionsFileName)
	data, err := os.ReadFile(b.path)
	if errors.Is(err, os.ErrNotExist) {
		return b
	}
	var file browserSessionsFile
	if err == nil {
		err = json.Unmarshal(data, &file)
	}
	if err != nil {
		log.Warn("signed-in browsers could not be read and must sign in again", "path", b.path, "error", err)
		return b
	}
	if file.CookieName == b.cookieName && file.Sessions != nil {
		b.sessions = file.Sessions
	}
	return b
}

// fromCookie reports whether the request's cookie signs it in, and the secret
// that cookie should hold from now on. The secret is empty when the browser
// should keep the cookie it has.
func (b *BrowserSessions) fromCookie(r *http.Request, token string) (secret string, ok bool) {
	c, err := r.Cookie(cookieName(token))
	if err != nil {
		return "", false
	}
	if tokensEqual(c.Value, token) {
		return b.upgrade(r), true
	}
	if b.use(c.Value) {
		return c.Value, true
	}
	return "", false
}

// signIn gives the requesting browser a session, keeping the one it already
// has: an installed app reopens its sign-in link on every launch.
func (b *BrowserSessions) signIn(w http.ResponseWriter, r *http.Request, token string) {
	secret, _ := b.fromCookie(r, token)
	if secret == "" {
		b.mu.Lock()
		var err error
		secret, err = b.create(r, time.Now())
		b.mu.Unlock()
		if err != nil {
			b.log.Warn("browser signed in only until the hub restarts", "path", b.path, "error", err)
		}
	}
	setAuthCookie(w, token, secret)
}

// upgrade replaces a cookie that holds the hub token with a secret of the
// browser's own. Tabs that ask together share one secret, so whichever
// response the browser applies last leaves it with the same session. It
// returns "" when the new session is not durable: the old cookie still works
// and a later request tries again.
func (b *BrowserSessions) upgrade(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	// Behind a reverse proxy only the forwarded address tells devices apart. It
	// can split a browser's requests but never join two that differ otherwise.
	browser := strings.Join([]string{host, strings.Join(r.Header.Values("X-Forwarded-For"), ","), r.UserAgent()}, "\n")

	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	maps.DeleteFunc(b.upgrades, func(_ string, u browserUpgrade) bool { return now.Sub(u.at) >= browserUpgradeWindow })
	if u, ok := b.upgrades[browser]; ok {
		return u.secret
	}
	secret, err := b.create(r, now)
	if err != nil {
		delete(b.sessions, hashBrowserSecret(secret))
		b.log.Warn("browser kept its old cookie", "path", b.path, "error", err)
		return ""
	}
	b.upgrades[browser] = browserUpgrade{secret: secret, at: now}
	return secret
}

// use reports whether secret belongs to a signed-in browser, and records the
// use when the record has gone stale.
func (b *BrowserSessions) use(secret string) bool {
	key := hashBrowserSecret(secret)
	b.mu.Lock()
	defer b.mu.Unlock()
	session, ok := b.sessions[key]
	now := time.Now()
	if !ok || session.expired(now) {
		return false
	}
	if now.Sub(session.LastUsedAt) >= browserUseInterval {
		session.LastUsedAt = now
		b.sessions[key] = session
		if err := b.save(now); err != nil {
			b.log.Warn("browser use not recorded", "path", b.path, "error", err)
		}
	}
	return true
}

// create adds a session for the requesting browser. The session works even
// when saving it fails; the error says it will not outlive this process. The
// caller holds b.mu.
func (b *BrowserSessions) create(r *http.Request, now time.Time) (string, error) {
	secret := rand.Text()
	userAgent := r.UserAgent()
	b.sessions[hashBrowserSecret(secret)] = browserSession{
		UserAgent:  userAgent[:min(len(userAgent), maxBrowserUserAgentBytes)],
		CreatedAt:  now,
		LastUsedAt: now,
	}
	return secret, b.save(now)
}

// save publishes the sessions that can still sign in. The caller holds b.mu.
func (b *BrowserSessions) save(now time.Time) error {
	maps.DeleteFunc(b.sessions, func(_ string, s browserSession) bool { return s.expired(now) })
	if b.path == "" {
		return nil
	}
	data, err := json.MarshalIndent(browserSessionsFile{CookieName: b.cookieName, Sessions: b.sessions}, "", "  ")
	if err != nil {
		return err
	}
	return fsatomic.Write(b.path, append(data, '\n'), 0o600)
}

func (s browserSession) expired(now time.Time) bool {
	return now.Sub(s.LastUsedAt) >= browserSessionLifetime
}

// hashBrowserSecret needs no salt or stretching: the secret is random and too
// long to guess.
func hashBrowserSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}
