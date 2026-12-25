package hubedge

import (
	"context"
	"crypto/rand"
	"io"
	"maps"
	"net/http"
	"strings"
	"time"
)

const (
	// SignInCodePath prefixes a single-use sign-in link. It has one segment more
	// than /auth/<token>, so a native app, which keeps the token out of such a
	// link as its credential, refuses this one instead of saving a dead code.
	SignInCodePath = "/auth/code/"

	// signInCodeLifetime leaves time to copy a link from a terminal to another
	// device.
	signInCodeLifetime = 10 * time.Minute
)

// signInCode is an unused code or device secret. It works only while the browser that made it is
// signed in, so signing that browser out takes its links along.
type signInCode struct {
	creator string // the browser session's key; empty for the terminal or a bearer client
	expires time.Time
}

// CreateSignInCode returns a link, relative to the hub, that signs in one
// browser once, and when it stops working. Codes do not outlive the hub
// process, nor the sign-in of the browser that ctx's request came from.
func (b *BrowserSessions) CreateSignInCode(ctx context.Context) (path string, expires time.Time) {
	code, expires := b.issue(ctx, b.codes)
	return SignInCodePath + code, expires
}

// issue adds a new secret to unused, one of b's maps, and drops the expired ones
// there.
func (b *BrowserSessions) issue(ctx context.Context, unused map[string]signInCode) (secret string, expires time.Time) {
	secret = rand.Text()
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	maps.DeleteFunc(unused, func(_ string, c signInCode) bool { return !now.Before(c.expires) })
	expires = now.Add(signInCodeLifetime)
	unused[hashBrowserSecret(secret)] = signInCode{creator: SignInID(ctx), expires: expires}
	return secret, expires
}

// works reports whether c can still sign anything in. The caller holds b.mu.
func (b *BrowserSessions) works(c signInCode, now time.Time) bool {
	_, creatorSignedIn := b.sessions[c.creator]
	return now.Before(c.expires) && (c.creator == "" || creatorSignedIn)
}

// codeWorks reports whether code can still sign a browser in. With spend set,
// it is the one caller the code works for.
func (b *BrowserSessions) codeWorks(code string, spend bool) bool {
	key := hashBrowserSecret(code)
	b.mu.Lock()
	defer b.mu.Unlock()
	c, ok := b.codes[key]
	if spend {
		delete(b.codes, key)
	}
	return ok && b.works(c, time.Now())
}

// HandleSignInCode serves the links CreateSignInCode makes. Fetching one only
// shows a page with a button, because link previewers and prefetching browsers
// fetch links nobody opened; pressing the button spends the code. A browser
// that is already signed in goes straight to the hub and leaves the code
// unused.
func HandleSignInCode(sessions *BrowserSessions) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodPost {
			w.Header().Set("Allow", "GET, HEAD, POST")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		post := r.Method == http.MethodPost
		secret, _ := sessions.fromCookie(r)
		if secret == "" {
			if !sessions.codeWorks(strings.TrimPrefix(r.URL.Path, SignInCodePath), post) {
				writeSignInPage(w, http.StatusUnauthorized, signInCodeSpentBody)
				return
			}
			if !post {
				writeSignInPage(w, http.StatusOK, signInCodeBody)
				return
			}
			secret = sessions.start(r)
		}
		setAuthCookie(w, sessions.token, secret)
		http.Redirect(w, r, "/", http.StatusSeeOther)
	}
}

func writeSignInPage(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, signInPageHead+body)
}

const signInPageHead = `<!doctype html>
<html lang="en">
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="color-scheme" content="light dark">
<title>Sign in to Evener</title>
<style>
body { font: 1rem/1.5 system-ui, sans-serif; max-width: 26rem; margin: 15vh auto 0; padding: 0 1.5rem; }
h1 { font-size: 1.375rem; }
button { font: inherit; font-weight: 600; min-height: 2.75rem; padding: 0 1.5rem; }
code { white-space: nowrap; }
</style>
`

// The form ignores a second press: it would find the code spent and could
// replace the response that carries the browser's cookie.
const signInCodeBody = `<h1>Sign in to Evener</h1>
<p>This link works once, for one browser. Sign in to use it for this one.</p>
<form method="post" onsubmit="if (this.dataset.sent) return false; this.dataset.sent = 'true'">
<button type="submit">Sign in</button>
</form>
`

const signInCodeSpentBody = `<h1>This sign-in link no longer works</h1>
<p>Each link signs in one browser and lasts ten minutes. This one has expired or was already used.</p>
<p>To get a new one, run <code>evener hub login-url</code> on the hub's computer. If another browser is signed in, you can also open <b>Settings → Clients</b> there.</p>
`
