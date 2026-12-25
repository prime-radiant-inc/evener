package hubedge

import (
	"cmp"
	"context"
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
	"slices"
	"strings"
	"sync"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/execsupport/fsatomic"
)

const (
	// browserSessionsFileName is the basename, beside TokenFileName, of the
	// records of signed-in browsers and paired devices.
	browserSessionsFileName = userdirs.BrowserSessionsFileName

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

// browserSession describes one signed-in browser or paired device. Its key in
// the store is the hash of the secret in that browser's cookie, or the one the
// device sends as a bearer; the hub never stores the secret.
type browserSession struct {
	Name       string    `json:"name,omitempty"` // what the user approved a device as
	UserAgent  string    `json:"user_agent"`
	CreatedAt  time.Time `json:"created_at"`   // when it signed in, or when an unused secret was made
	LastUsedAt time.Time `json:"last_used_at"` // zero until a device first uses its secret
	// Creator is the key of the sign-in that made an unused pairing link, and
	// whose end cancels it.
	Creator string `json:"creator,omitempty"`
}

// browserSessionsFile is the durable form. CookieName ties the sessions to the
// hub token that admitted them, so replacing the token signs all of them out.
type browserSessionsFile struct {
	CookieName string                    `json:"cookie_name"`
	Sessions   map[string]browserSession `json:"sessions"`
}

// BrowserSessions holds the browsers and paired devices signed in to one hub.
type BrowserSessions struct {
	path  string // empty keeps sessions in memory only
	token string // the hub token; empty disables the guard
	log   *slog.Logger

	mu       sync.Mutex
	loaded   bool // the stored sessions are in sessions, so a save cannot lose any
	sessions map[string]browserSession
	upgrades map[string]browserUpgrade
	codes    map[string]signInCode // unused, by hash
	// open holds each browser's requests in progress, its socket among them, so
	// that revoking the browser ends them.
	open map[string]map[*http.Request]context.CancelFunc
}

type browserUpgrade struct {
	secret string
	at     time.Time
}

// LoadBrowserSessions reads the browsers signed in with token from
// hubStateRoot, beside the token itself. A file it cannot read never stops the
// hub. Without a state root, or without a token to guard anything, sessions
// live in memory.
func LoadBrowserSessions(hubStateRoot, token string, log *slog.Logger) *BrowserSessions {
	b := &BrowserSessions{
		token:    token,
		log:      log,
		sessions: map[string]browserSession{},
		upgrades: map[string]browserUpgrade{},
		codes:    map[string]signInCode{},
		open:     map[string]map[*http.Request]context.CancelFunc{},
	}
	if hubStateRoot == "" || token == "" {
		b.loaded = true
		return b
	}
	b.path = filepath.Join(hubStateRoot, browserSessionsFileName)
	if err := b.load(); err != nil {
		log.Warn("signed-in browsers could not be read yet and will be tried again", "path", b.path, "error", err)
	}
	return b
}

// load adds the stored sessions once. A failed read leaves the file for a later
// call to read; a damaged file costs its browsers a new sign-in. The caller
// holds b.mu, except while constructing b.
func (b *BrowserSessions) load() error {
	if b.loaded {
		return nil
	}
	data, err := os.ReadFile(b.path)
	if errors.Is(err, os.ErrNotExist) {
		b.loaded = true
		return nil
	}
	if err != nil {
		return err
	}
	b.loaded = true
	var file browserSessionsFile
	if err := json.Unmarshal(data, &file); err != nil {
		b.log.Warn("signed-in browsers could not be read and must sign in again", "path", b.path, "error", err)
		return nil
	}
	if file.CookieName == cookieName(b.token) {
		maps.Copy(b.sessions, file.Sessions)
	}
	return nil
}

// fromCookie reports whether the request's cookie signs it in, and the secret
// that cookie should hold from now on. The secret is empty when the browser
// should keep the cookie it has.
func (b *BrowserSessions) fromCookie(r *http.Request) (secret string, ok bool) {
	c, err := r.Cookie(cookieName(b.token))
	if err != nil {
		return "", false
	}
	if tokensEqual(c.Value, b.token) {
		return b.upgrade(r), true
	}
	if b.use(c.Value, r.UserAgent()) {
		return c.Value, true
	}
	return "", false
}

// fromBearer returns the request's bearer credential when it signs the request
// in: a paired device's secret, or the hub token. Otherwise it returns "".
func (b *BrowserSessions) fromBearer(r *http.Request) string {
	credential := bearerToken(r)
	if tokensEqual(credential, b.token) || b.use(credential, r.UserAgent()) {
		return credential
	}
	return ""
}

// SignInPath returns a sign-in link, relative to the hub, that carries only
// what the request already holds: the secret of a browser or a device, so
// whoever opens the link joins its session, or a bearer client's hub token. It
// returns "" when there is neither, or when a browser's cookie still has to hold
// the hub token.
func (b *BrowserSessions) SignInPath(r *http.Request) string {
	credential, signedIn := b.fromCookie(r)
	if !signedIn {
		credential = b.fromBearer(r)
	}
	if credential == "" {
		return ""
	}
	return AuthURLFor("", credential)
}

// signIn signs in the browser that opened a link carrying credential, and
// reports whether it is signed in. A browser keeps the session it already has:
// an installed app reopens its link on every launch, and one that shares its
// cookies with a signed-in browser works even after its own link expires.
// Otherwise the hub token starts a session, and the secret of another browser
// or a device joins its session.
func (b *BrowserSessions) signIn(w http.ResponseWriter, r *http.Request, credential string) bool {
	secret, _ := b.fromCookie(r)
	switch {
	case secret != "":
	case tokensEqual(credential, b.token):
		secret = b.start(r)
	case b.use(credential, r.UserAgent()):
		secret = credential
	default:
		return false
	}
	setAuthCookie(w, b.token, secret)
	return true
}

// start signs the requesting browser in as a new session.
func (b *BrowserSessions) start(r *http.Request) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	secret, err := b.create(r, time.Now())
	if err != nil {
		b.log.Warn("browser signed in only until the hub restarts", "path", b.path, "error", err)
	}
	return secret
}

type browserSessionContextKey struct{}

// SignInID returns the ID List gives the sign-in ctx's request came from, or ""
// for a request that presented the hub token.
func SignInID(ctx context.Context) string {
	id, _ := ctx.Value(browserSessionContextKey{}).(string)
	return id
}

// Admit ties a request to the sign-in List calls key: List can tell which one is
// asking, and Revoke ends the request. The request arrives already ended when
// that sign-in is gone. The caller must call done when the request finishes.
func (b *BrowserSessions) Admit(r *http.Request, key string) (admitted *http.Request, done func()) {
	ctx, cancel := context.WithCancel(context.WithValue(r.Context(), browserSessionContextKey{}, key))
	admitted = r.WithContext(ctx)

	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.sessions[key]; !ok { // revoked since the credential was checked
		cancel()
		return admitted, cancel
	}
	if b.open[key] == nil {
		b.open[key] = map[*http.Request]context.CancelFunc{}
	}
	b.open[key][admitted] = cancel
	return admitted, func() {
		cancel()
		b.mu.Lock()
		defer b.mu.Unlock()
		delete(b.open[key], admitted)
		if len(b.open[key]) == 0 {
			delete(b.open, key)
		}
		if session, ok := b.sessions[key]; ok {
			b.recordUse(key, session, time.Now())
		}
	}
}

// List describes the signed-in browsers and devices, the one ctx's request came
// from first and the rest by most recent use. A device its user approved is
// listed before it first connects; a pairing link nobody has used is not.
func (b *BrowserSessions) List(ctx context.Context) ([]appwire.SignInEntry, error) {
	current := SignInID(ctx)
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.load(); err != nil {
		return nil, err
	}
	now := time.Now()
	entries := []appwire.SignInEntry{}
	for id, s := range b.sessions {
		if s.expired(now) || s.unused() && s.Name == "" {
			continue
		}
		if len(b.open[id]) > 0 { // a page's socket stays open for days without a new request
			s.LastUsedAt = now
		}
		entry := appwire.SignInEntry{
			ID:        id,
			Name:      s.Name,
			UserAgent: s.UserAgent,
			CreatedAt: s.CreatedAt.UnixMilli(),
			Current:   id == current,
		}
		if !s.unused() {
			entry.LastUsedAt = s.LastUsedAt.UnixMilli()
		}
		entries = append(entries, entry)
	}
	slices.SortFunc(entries, func(x, y appwire.SignInEntry) int {
		if x.Current != y.Current {
			if x.Current {
				return -1
			}
			return 1
		}
		return cmp.Or(cmp.Compare(y.LastUsedAt, x.LastUsedAt), cmp.Compare(y.CreatedAt, x.CreatedAt), cmp.Compare(x.ID, y.ID))
	})
	return entries, nil
}

// Revoke signs out the browser or device List calls id, along with any installed
// app that shares its session, cancels the unused pairing links it made, and
// ends its requests in progress. A revocation that cannot be saved fails and
// changes nothing, because a restart would undo it.
func (b *BrowserSessions) Revoke(id string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.load(); err != nil {
		return err
	}
	if _, ok := b.sessions[id]; !ok {
		return nil
	}
	before := maps.Clone(b.sessions)
	maps.DeleteFunc(b.sessions, func(key string, s browserSession) bool { return key == id || s.Creator == id })
	if err := b.save(time.Now()); err != nil {
		b.sessions = before
		return err
	}
	maps.DeleteFunc(b.upgrades, func(_ string, u browserUpgrade) bool { return hashBrowserSecret(u.secret) == id })
	for _, cancel := range b.open[id] {
		cancel()
	}
	return nil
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

// use reports whether secret belongs to a signed-in browser or device, and
// records the use when the record has gone stale. The first use of a device's
// secret signs it in, as userAgent.
func (b *BrowserSessions) use(secret, userAgent string) bool {
	key := hashBrowserSecret(secret)
	b.mu.Lock()
	defer b.mu.Unlock()
	_ = b.load() // a failure was reported at startup, and save reports the next one
	session, ok := b.sessions[key]
	now := time.Now()
	if !ok || session.expired(now) {
		return false
	}
	if session.unused() { // its zero LastUsedAt is stale, so recordUse saves it
		session = browserSession{Name: session.Name, UserAgent: storedUserAgent(userAgent), CreatedAt: now}
	}
	b.recordUse(key, session, now)
	return true
}

// recordUse updates a session's record when it has gone stale. The caller holds
// b.mu.
func (b *BrowserSessions) recordUse(key string, session browserSession, now time.Time) {
	if now.Sub(session.LastUsedAt) < browserUseInterval {
		return
	}
	session.LastUsedAt = now
	b.sessions[key] = session
	if err := b.save(now); err != nil {
		b.log.Warn("browser use not recorded", "path", b.path, "error", err)
	}
}

// create adds a session for the requesting browser, with add's guarantees. The
// caller holds b.mu.
func (b *BrowserSessions) create(r *http.Request, now time.Time) (string, error) {
	return b.add(browserSession{UserAgent: storedUserAgent(r.UserAgent()), CreatedAt: now, LastUsedAt: now})
}

// add stores a session created just now under a new secret. The secret works
// even when saving it fails; the error says it will not outlive this process.
// The caller holds b.mu.
func (b *BrowserSessions) add(session browserSession) (string, error) {
	secret := rand.Text()
	b.sessions[hashBrowserSecret(secret)] = session
	return secret, b.save(session.CreatedAt)
}

func storedUserAgent(userAgent string) string {
	return userAgent[:min(len(userAgent), maxBrowserUserAgentBytes)]
}

// save publishes the sessions that can still sign in. The caller holds b.mu.
func (b *BrowserSessions) save(now time.Time) error {
	maps.DeleteFunc(b.sessions, func(_ string, s browserSession) bool { return s.expired(now) })
	if b.path == "" {
		return nil
	}
	if err := b.load(); err != nil {
		return err
	}
	data, err := json.MarshalIndent(browserSessionsFile{CookieName: cookieName(b.token), Sessions: b.sessions}, "", "  ")
	if err != nil {
		return err
	}
	return fsatomic.Write(b.path, append(data, '\n'), 0o600)
}

// unused reports whether s is a device's secret that has never signed in.
func (s browserSession) unused() bool { return s.LastUsedAt.IsZero() }

func (s browserSession) expired(now time.Time) bool {
	if s.unused() {
		return now.Sub(s.CreatedAt) >= deviceSecretLifetime
	}
	return now.Sub(s.LastUsedAt) >= browserSessionLifetime
}

// hashBrowserSecret needs no salt or stretching: the secret is random and too
// long to guess.
func hashBrowserSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}
