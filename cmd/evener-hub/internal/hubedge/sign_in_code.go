package hubedge

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"maps"
	"mime"
	"net/http"
	"strings"
	"time"
)

const (
	// SignInCodePath prefixes a single-use sign-in link. It has one segment more
	// than /auth/<token>, so a native app exchanges it for a bearer secret of its
	// own instead of saving the single-use code directly.
	SignInCodePath = "/auth/code/"

	// signInCodeLifetime leaves time to copy a link from a terminal to another
	// device.
	signInCodeLifetime = 10 * time.Minute
)

// signInCode is an unused code. It works only while the browser or device that
// made it is signed in, so signing that one out takes its links along.
type signInCode struct {
	creator string // the sign-in's ID; empty for the terminal or a hub-token bearer
	expires time.Time
}

// CreateSignInCode returns a link, relative to the hub, that signs in one
// browser once, and when it stops working. Codes do not outlive the hub
// process, nor the sign-in that ctx's request came from.
func (b *BrowserSessions) CreateSignInCode(ctx context.Context) (path string, expires time.Time) {
	code := rand.Text()
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	maps.DeleteFunc(b.codes, func(_ string, c signInCode) bool { return !now.Before(c.expires) })
	expires = now.Add(signInCodeLifetime)
	b.codes[hashBrowserSecret(code)] = signInCode{creator: SignInID(ctx), expires: expires}
	return SignInCodePath + code, expires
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
	if !ok || !time.Now().Before(c.expires) {
		return false
	}
	_, creatorSignedIn := b.sessions[c.creator]
	return c.creator == "" || creatorSignedIn
}

// HandleSignInCode serves the links CreateSignInCode makes. Fetching one only
// shows a page with a button, because link previewers and prefetching browsers
// fetch links nobody opened; pressing the button spends the code. A browser
// that is already signed in goes straight to the hub and leaves the code
// unused.
func HandleSignInCode(sessions *BrowserSessions) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodPost && r.Method != http.MethodPut {
			w.Header().Set("Allow", "GET, HEAD, POST, PUT")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		// Native clients exchange over PUT so older hubs (which only allow
		// GET, HEAD, and POST) return 405 without spending the browser link.
		if r.Method == http.MethodPut {
			if r.Header.Get("Origin") != "" {
				http.Error(w, "origin not allowed", http.StatusForbidden)
				return
			}
			if !acceptsJSON(r.Header.Get("Accept")) {
				http.Error(w, "not acceptable", http.StatusNotAcceptable)
				return
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			if !sessions.codeWorks(strings.TrimPrefix(r.URL.Path, SignInCodePath), true) {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, "{\"error\":\"expired\"}\n")
				return
			}
			_ = json.NewEncoder(w).Encode(struct {
				Token string `json:"token"`
			}{Token: sessions.start(r)})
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

func acceptsJSON(accept string) bool {
	for part := range strings.SplitSeq(accept, ",") {
		if mediaType, _, err := mime.ParseMediaType(part); err == nil && mediaType == "application/json" {
			return true
		}
	}
	return false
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
