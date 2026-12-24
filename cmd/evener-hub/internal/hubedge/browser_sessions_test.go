package hubedge

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/cmd/evener-hub/internal/hubtest"
)

func newTestBrowserSessions(token string) *BrowserSessions {
	return LoadBrowserSessions("", token, slog.New(slog.DiscardHandler))
}

// signInForTest opens the sign-in link and returns the browser's new cookie.
// Any cookies are presented the way a returning browser presents them.
func signInForTest(t *testing.T, sessions *BrowserSessions, token, userAgent string, cookies ...*http.Cookie) *http.Cookie {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/auth/"+token, nil)
	req.Header.Set("User-Agent", userAgent)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	HandleAuth(token, sessions)(rec, req)
	set := rec.Result().Cookies()
	if rec.Code != http.StatusFound || len(set) != 1 {
		t.Fatalf("sign-in: status %d with %d cookies, want 302 with 1", rec.Code, len(set))
	}
	return set[0]
}

// requestWithCookie sends a guarded request from one browser and returns the
// status with the cookie the guard set, if any.
func requestWithCookie(sessions *BrowserSessions, token, value, addr, userAgent string) (int, *http.Cookie) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = addr
	req.Header.Set("User-Agent", userAgent)
	req.AddCookie(&http.Cookie{Name: cookieName(token), Value: value})
	rec := httptest.NewRecorder()
	AuthGuard(token, sessions)(okHandler()).ServeHTTP(rec, req)
	for _, c := range rec.Result().Cookies() {
		return rec.Code, c
	}
	return rec.Code, nil
}

func loadTestBrowserSessions(root, token string) *BrowserSessions {
	return LoadBrowserSessions(root, token, slog.New(slog.DiscardHandler))
}

func TestBrowserSessions_StoreHoldsOnlyAHash(t *testing.T) {
	root := t.TempDir()
	cookie := signInForTest(t, loadTestBrowserSessions(root, "secret"), "secret", "Browser/1 "+strings.Repeat("x", 1<<16))
	path := filepath.Join(root, browserSessionsFileName)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	hubtest.AssertFileMode0600(t, info, "the browser sessions")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte(cookie.Value)) || !bytes.Contains(data, []byte("Browser/1")) {
		t.Fatal("the store must describe the browser without holding its secret")
	}
	if len(data) > 4096 {
		t.Fatalf("one browser's record takes %d bytes", len(data))
	}
	// A stored hash is not itself a credential.
	if code, _ := requestWithCookie(loadTestBrowserSessions(root, "secret"), "secret", hashBrowserSecret(cookie.Value), "192.0.2.1:1", "Browser/1"); code != http.StatusUnauthorized {
		t.Fatalf("stored hash presented as a cookie: status %d, want 401", code)
	}
}

// An installed app opens its sign-in link on every launch. It must keep the
// session it has instead of adding one per launch.
func TestBrowserSessions_SignInLinkKeepsTheBrowsersSession(t *testing.T) {
	sessions := newTestBrowserSessions("secret")
	first := signInForTest(t, sessions, "secret", "Browser/1")
	again := signInForTest(t, sessions, "secret", "Browser/1", first)
	if again.Value != first.Value {
		t.Fatal("a signed-in browser got a second session from the sign-in link")
	}
	other := signInForTest(t, sessions, "secret", "Browser/1")
	if other.Value == first.Value {
		t.Fatal("a browser without a cookie was given another browser's session")
	}
}

// An installed app's saved link carries the installing browser's secret, which
// may expire before the browser that shares its cookies signs in again.
func TestBrowserSessions_BrowserLink(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sessions := newTestBrowserSessions("secret")
		open := func(link string, cookies ...*http.Cookie) (int, string) {
			t.Helper()
			req := httptest.NewRequest(http.MethodGet, "/auth/"+link, nil)
			for _, c := range cookies {
				req.AddCookie(c)
			}
			rec := httptest.NewRecorder()
			HandleAuth("secret", sessions)(rec, req)
			for _, c := range rec.Result().Cookies() {
				return rec.Code, c.Value
			}
			return rec.Code, ""
		}
		installer := signInForTest(t, sessions, "secret", "Browser/1")
		if code, value := open(installer.Value); code != http.StatusFound || value != installer.Value {
			t.Fatalf("link with a browser's secret: status %d, joined %v; want 302 and joined", code, value == installer.Value)
		}
		other := signInForTest(t, sessions, "secret", "Browser/2")
		if code, value := open(installer.Value, other); code != http.StatusFound || value != other.Value {
			t.Errorf("signed-in browser opening another's link: status %d, kept its session %v; want 302 and kept", code, value == other.Value)
		}
		if code, value := open(hashBrowserSecret(installer.Value)); code != http.StatusUnauthorized || value != "" {
			t.Errorf("link with a stored hash: status %d, signed in %v; want 401", code, value != "")
		}

		time.Sleep(browserSessionLifetime)
		if code, value := open(installer.Value); code != http.StatusUnauthorized || value != "" {
			t.Errorf("expired link: status %d, signed in %v; want 401", code, value != "")
		}
		current := signInForTest(t, sessions, "secret", "Browser/1")
		if code, value := open(installer.Value, current); code != http.StatusFound || value != current.Value {
			t.Errorf("expired link in a signed-in browser: status %d, kept its session %v; want 302 and kept", code, value == current.Value)
		}
	})
}

// A sign-in link that carries the token upgrades the old cookie too.
func TestBrowserSessions_SignInLinkReplacesTokenCookie(t *testing.T) {
	sessions := newTestBrowserSessions("secret")
	cookie := signInForTest(t, sessions, "secret", "Browser/1", &http.Cookie{Name: cookieName("secret"), Value: "secret"})
	if cookie.Value == "secret" {
		t.Fatal("the cookie still holds the hub token")
	}
	if code, _ := requestWithCookie(sessions, "secret", cookie.Value, "192.0.2.1:1", "Browser/1"); code != http.StatusOK {
		t.Fatalf("new cookie: status %d, want 200", code)
	}
}

func TestBrowserSessions_UpgradeIsPerBrowser(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sessions := newTestBrowserSessions("secret")
		upgrade := func(addr, userAgent string) string {
			t.Helper()
			code, cookie := requestWithCookie(sessions, "secret", "secret", addr, userAgent)
			if code != http.StatusOK || cookie == nil || cookie.Value == "secret" {
				t.Fatalf("old cookie from %s: status %d, upgraded %v", addr, code, cookie != nil)
			}
			return cookie.Value
		}
		first := upgrade("192.0.2.1:1000", "Browser/1")
		if upgrade("192.0.2.1:2000", "Browser/1") != first {
			t.Error("a second tab got a session of its own")
		}
		if upgrade("192.0.2.2:1000", "Browser/1") == first {
			t.Error("a browser on another device shares the session")
		}
		if upgrade("192.0.2.1:1000", "Browser/2") == first {
			t.Error("another browser on the device shares the session")
		}
		time.Sleep(browserUpgradeWindow)
		if upgrade("192.0.2.1:1000", "Browser/1") == first {
			t.Error("a later browser shares the session")
		}
	})
}

// Behind a reverse proxy every browser has the proxy's address, so the
// forwarded address tells two devices with the same browser build apart.
func TestBrowserSessions_UpgradeIsPerBrowserBehindAProxy(t *testing.T) {
	sessions := newTestBrowserSessions("secret")
	upgrade := func(forwardedFor string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "127.0.0.1:1000"
		req.Header.Set("User-Agent", "Browser/1")
		req.Header.Set("X-Forwarded-For", forwardedFor)
		req.AddCookie(&http.Cookie{Name: cookieName("secret"), Value: "secret"})
		rec := httptest.NewRecorder()
		AuthGuard("secret", sessions)(okHandler()).ServeHTTP(rec, req)
		set := rec.Result().Cookies()
		if rec.Code != http.StatusOK || len(set) != 1 {
			t.Fatalf("old cookie from %s: status %d with %d cookies, want 200 with 1", forwardedFor, rec.Code, len(set))
		}
		return set[0].Value
	}
	first := upgrade("192.0.2.1")
	if upgrade("192.0.2.1") != first {
		t.Error("a second tab got a session of its own")
	}
	if upgrade("192.0.2.2") == first {
		t.Error("a browser on another device shares the session")
	}
}

func TestBrowserSessions_UseSlidesTheLifetimeWithoutWritingEachTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		sessions := loadTestBrowserSessions(root, "secret")
		cookie := signInForTest(t, sessions, "secret", "Browser/1")
		stat := func() os.FileInfo {
			t.Helper()
			info, err := os.Stat(filepath.Join(root, browserSessionsFileName))
			if err != nil {
				t.Fatal(err)
			}
			return info
		}
		use := func(want int) {
			t.Helper()
			if code, _ := requestWithCookie(sessions, "secret", cookie.Value, "192.0.2.1:1", "Browser/1"); code != want {
				t.Fatalf("status %d, want %d", code, want)
			}
		}
		written := stat()
		for range 20 {
			time.Sleep(time.Minute)
			use(http.StatusOK)
		}
		if !os.SameFile(written, stat()) {
			t.Fatal("ordinary requests rewrote the store")
		}

		// Two uses, each most of a lifetime apart, outlast a single lifetime,
		// and a restart keeps what the last use earned.
		time.Sleep(300 * 24 * time.Hour)
		use(http.StatusOK)
		time.Sleep(300 * 24 * time.Hour)
		sessions = loadTestBrowserSessions(root, "secret")
		use(http.StatusOK)

		time.Sleep(browserSessionLifetime)
		use(http.StatusUnauthorized)
		signInForTest(t, sessions, "secret", "Browser/2")
		data, err := os.ReadFile(filepath.Join(root, browserSessionsFileName))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(data, []byte("Browser/1")) {
			t.Fatal("an expired browser stays in the store")
		}
	})
}

// Replacing the hub token is how an operator cuts off every client. A secret
// issued under the old token must not work under the new cookie name.
func TestBrowserSessions_NewTokenSignsBrowsersOut(t *testing.T) {
	root := t.TempDir()
	cookie := signInForTest(t, loadTestBrowserSessions(root, "old"), "old", "Browser/1")
	if code, _ := requestWithCookie(loadTestBrowserSessions(root, "new"), "new", cookie.Value, "192.0.2.1:1", "Browser/1"); code != http.StatusUnauthorized {
		t.Fatalf("status %d, want 401", code)
	}
}

func TestBrowserSessions_DamagedStoreAllowsNewSignIn(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, browserSessionsFileName), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	cookie := signInForTest(t, LoadBrowserSessions(root, "secret", slog.New(slog.NewTextHandler(&logs, nil))), "secret", "Browser/1")
	if logs.Len() == 0 {
		t.Error("the damaged store was not reported")
	}
	if code, _ := requestWithCookie(loadTestBrowserSessions(root, "secret"), "secret", cookie.Value, "192.0.2.1:1", "Browser/1"); code != http.StatusOK {
		t.Fatalf("after a reload: status %d, want 200", code)
	}
}

// A store that cannot be read for a moment is neither lost nor overwritten:
// its browsers are signed in again as soon as it can be read.
func TestBrowserSessions_UnreadableStoreIsKeptUntilItCanBeRead(t *testing.T) {
	root := t.TempDir()
	earlier := signInForTest(t, loadTestBrowserSessions(root, "secret"), "secret", "Browser/1")
	path := filepath.Join(root, browserSessionsFileName)
	aside := path + ".aside"
	if err := os.Rename(path, aside); err != nil {
		t.Fatal(err)
	}
	// Reading a directory fails for every user, including root.
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	sessions := LoadBrowserSessions(root, "secret", slog.New(slog.NewTextHandler(&logs, nil)))
	if logs.Len() == 0 {
		t.Error("the unreadable store was not reported")
	}
	during := signInForTest(t, sessions, "secret", "Browser/2")
	if code, set := requestWithCookie(sessions, "secret", "secret", "192.0.2.1:1", "Browser/3"); code != http.StatusOK || set != nil {
		t.Errorf("old cookie: status %d, replaced %v; want 200 and kept", code, set != nil)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(aside, path); err != nil {
		t.Fatal(err)
	}

	after := signInForTest(t, sessions, "secret", "Browser/4")
	for _, reader := range []*BrowserSessions{sessions, loadTestBrowserSessions(root, "secret")} {
		for name, cookie := range map[string]*http.Cookie{"earlier": earlier, "during": during, "after": after} {
			if code, _ := requestWithCookie(reader, "secret", cookie.Value, "192.0.2.1:1", "Browser/1"); code != http.StatusOK {
				t.Errorf("browser signed in %s the failure: status %d, want 200", name, code)
			}
		}
	}
}

// A store that cannot be written must not lock anyone out: sign-in works for
// this process, and a browser keeps an old cookie that still outlives it.
func TestBrowserSessions_UnwritableStoreKeepsBrowsersSignedIn(t *testing.T) {
	var logs bytes.Buffer
	sessions := LoadBrowserSessions(filepath.Join(t.TempDir(), "missing"), "secret", slog.New(slog.NewTextHandler(&logs, nil)))

	code, set := requestWithCookie(sessions, "secret", "secret", "192.0.2.1:1", "Browser/1")
	if code != http.StatusOK || set != nil {
		t.Fatalf("old cookie: status %d, replaced %v; want 200 and kept", code, set != nil)
	}
	req := httptest.NewRequest(http.MethodGet, "/manifest.webmanifest", nil)
	req.AddCookie(&http.Cookie{Name: cookieName("secret"), Value: "secret"})
	if path := sessions.SignInPath(req, "secret"); strings.Contains(path, "secret") {
		t.Fatal("a browser that kept its old cookie is handed the hub token")
	}
	cookie := signInForTest(t, sessions, "secret", "Browser/1")
	if code, _ := requestWithCookie(sessions, "secret", cookie.Value, "192.0.2.1:1", "Browser/1"); code != http.StatusOK {
		t.Fatalf("new sign-in: status %d, want 200", code)
	}
	if logs.Len() == 0 {
		t.Error("the failed writes were not reported")
	}
	if strings.Contains(logs.String(), cookie.Value) {
		t.Error("the log holds the browser's secret")
	}
}
