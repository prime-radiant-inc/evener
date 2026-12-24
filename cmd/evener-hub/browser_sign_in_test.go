package hub

import (
	"bytes"
	"io"
	"io/fs"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/coder/websocket"
)

// signInBrowser opens the hub's sign-in link and returns the cookie it set.
func signInBrowser(t *testing.T, client *http.Client, hubURL string) *http.Cookie {
	t.Helper()
	resp, err := client.Get(hubURL + "/auth/" + publicationToken)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	cookies := resp.Cookies()
	if resp.StatusCode != http.StatusFound || len(cookies) != 1 {
		t.Fatalf("sign-in: status %d with %d cookies, want 302 with 1", resp.StatusCode, len(cookies))
	}
	return cookies[0]
}

// browserGet requests a protected route the way a page does and returns the
// status with any cookie the hub set.
func browserGet(t *testing.T, client *http.Client, target string, cookie *http.Cookie) (int, *http.Cookie) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Error(err)
		return 0, nil
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	for _, set := range resp.Cookies() {
		return resp.StatusCode, set
	}
	return resp.StatusCode, nil
}

// openBrowserSocket opens /rpc with only the cookie, from the hub's own
// origin, and returns any cookie set on the upgrade response.
func openBrowserSocket(t *testing.T, hubURL string, cookie *http.Cookie) *http.Cookie {
	t.Helper()
	conn, resp, err := websocket.Dial(t.Context(), strings.Replace(hubURL, "http://", "ws://", 1)+"/rpc", &websocket.DialOptions{
		HTTPHeader: http.Header{"Cookie": {cookie.Name + "=" + cookie.Value}, "Origin": {hubURL}},
	})
	if err != nil {
		t.Fatalf("open /rpc with the browser cookie: %v", err)
	}
	defer func() { _ = conn.CloseNow() }()
	for _, set := range resp.Cookies() {
		return set
	}
	return nil
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func TestBrowserSignInSurvivesHubRestart(t *testing.T) {
	root, state := endpointTestRoot(t)
	path := endpointTestConfig(t, root, state, "127.0.0.1:0")
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar, Transport: &http.Transport{DisableKeepAlives: true}, CheckRedirect: noRedirect}

	report, stop := startPublicationHub(t, path, state, io.Discard)
	cookie := signInBrowser(t, client, report.Running.LocalURL)
	if cookie.Value == publicationToken || cookie.Value == "" {
		t.Fatal("the browser cookie must hold its own secret, not the hub token")
	}
	if !cookie.HttpOnly || cookie.Secure || cookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("cookie attributes over plain http: HttpOnly=%v Secure=%v SameSite=%v", cookie.HttpOnly, cookie.Secure, cookie.SameSite)
	}
	if status, _ := browserGet(t, client, report.Running.LocalURL+"/api/debug/subscriptions", nil); status != http.StatusOK {
		t.Fatalf("signed-in browser: status %d, want 200", status)
	}
	openBrowserSocket(t, report.Running.LocalURL, cookie)
	stop()

	report, stop = startPublicationHub(t, path, state, io.Discard)
	defer stop()
	if status, _ := browserGet(t, client, report.Running.LocalURL+"/api/debug/subscriptions", nil); status != http.StatusOK {
		t.Fatalf("signed-in browser after a hub restart: status %d, want 200", status)
	}
	openBrowserSocket(t, report.Running.LocalURL, cookie)

	// The secret authorizes a browser. Nothing under the state root may hold it.
	err = filepath.WalkDir(state, func(name string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		data, err := os.ReadFile(name)
		if err == nil && bytes.Contains(data, []byte(cookie.Value)) {
			t.Errorf("%s holds the browser's secret", name)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestBrowserHoldingTheHubTokenIsUpgradedInPlace(t *testing.T) {
	root, state := endpointTestRoot(t)
	path := endpointTestConfig(t, root, state, "127.0.0.1:0")
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, CheckRedirect: noRedirect}
	report, stop := startPublicationHub(t, path, state, io.Discard)
	name := signInBrowser(t, client, report.Running.LocalURL).Name
	legacy := &http.Cookie{Name: name, Value: publicationToken}

	// Several restored tabs present the old cookie at once.
	const tabs = 8
	upgraded := make([]*http.Cookie, tabs)
	var wg sync.WaitGroup
	for i := range tabs {
		wg.Go(func() {
			status, set := browserGet(t, client, report.Running.LocalURL+"/api/debug/subscriptions", legacy)
			if status != http.StatusOK || set == nil {
				t.Errorf("tab %d: status %d, cookie set %v", i, status, set != nil)
				return
			}
			upgraded[i] = set
		})
	}
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}
	for i, set := range upgraded {
		if set.Name != name || set.Value == publicationToken || set.Value != upgraded[0].Value {
			t.Fatalf("tab %d was not moved to the browser's one secret", i)
		}
	}
	if set := openBrowserSocket(t, report.Running.LocalURL, legacy); set == nil || set.Value == publicationToken {
		t.Fatal("a tab that only reconnects its socket was not upgraded")
	}
	stop()

	report, stop = startPublicationHub(t, path, state, io.Discard)
	defer stop()
	target, err := url.JoinPath(report.Running.LocalURL, "/api/debug/subscriptions")
	if err != nil {
		t.Fatal(err)
	}
	if status, _ := browserGet(t, client, target, &http.Cookie{Name: name, Value: upgraded[0].Value}); status != http.StatusOK {
		t.Fatalf("upgraded browser after a hub restart: status %d, want 200", status)
	}
}
